package roost

import (
	"archive/tar"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The move from batch bundles (YYYY/MM/YYYY-MM-DD-NN, before 2026-11-28) to
// one bundle per session runs in four steps, each its own command, so every
// step can be checked before the next:
//
//	plan    decide every session's new name once, from the old manifests
//	copy    publish the per-session bundles, old bundle by old bundle
//	check   from the manifests alone, every old file is in a new bundle
//	switch  point the record at the new bundles
//
// Nothing here removes an old bundle; that is left to a person. Archiving
// pauses from plan to switch, so new bundles cannot take a planned name.

// migrateSchema is part of the record: the plan and where each bundle went.
const migrateSchema = `
CREATE TABLE IF NOT EXISTS moves (
 old_bundle TEXT NOT NULL,
 entry TEXT NOT NULL,
 sha256 TEXT NOT NULL,
 snapshot TEXT NOT NULL,
 PRIMARY KEY (old_bundle, entry)
);
CREATE INDEX IF NOT EXISTS moves_snapshot ON moves (snapshot);
CREATE TABLE IF NOT EXISTS snapshots (
 snapshot TEXT PRIMARY KEY,
 last_old TEXT NOT NULL,
 created INTEGER NOT NULL,
 bundle TEXT NOT NULL DEFAULT ''
);
`

// isOldBundle is a bundle named before 2026-11-28, YYYY/MM/name.
func isOldBundle(bundle string) bool { return strings.Count(bundle, "/") == 2 }

// migrating says whether a planned move has not been switched yet.
func (m *App) migrating(ctx context.Context) (bool, error) {
	v, err := m.rec.meta(ctx, "migration")
	return v == "planned", err
}

func (m *App) cmdMigrate(ctx context.Context, out io.Writer, args []string) error {
	if len(args) == 0 {
		return errUsage
	}
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	dry := fs.Bool("dry-run", false, "")
	titlesFile := fs.String("codex-titles", "", "")
	maxGB := fs.Float64("max-gb", 0, "")
	pos, err := parseFlags(fs, args[1:])
	if err != nil || len(pos) > 0 {
		return errUsage
	}
	switch args[0] {
	case "plan":
		return m.migratePlan(ctx, out, *titlesFile, *dry)
	case "copy":
		return m.migrateCopy(ctx, out, int64(*maxGB*(1<<30)))
	case "check":
		return m.migrateCheck(ctx, out)
	case "switch":
		return m.migrateSwitch(ctx, out)
	}
	return errUsage
}

// plannedSnapshot is one new bundle and the old entries it takes.
type plannedSnapshot struct {
	Snapshot
	gen     int
	lastOld string
	created time.Time
	moves   [][3]string // old bundle, entry, sha256
}

// migratePlan names every new bundle. A file stored in several old bundles
// (a session resumed after it was archived) has a version per bundle: a
// session's oldest versions go in its first bundle, the next in -2, and so
// on, so a later bundle always holds later bytes.
func (m *App) migratePlan(ctx context.Context, out io.Writer, titlesFile string, dry bool) error {
	if !dry {
		unlock, err := m.lock()
		if err != nil {
			return err
		}
		defer unlock()
	}
	if v, err := m.rec.meta(ctx, "migration"); err != nil || v != "" {
		return errors.Join(err, fmt.Errorf("a move is already %s", v))
	}
	all, err := manifests(m.Config.ArchiveDir, nil)
	if err != nil {
		return err
	}
	var olds []Manifest
	for _, man := range all {
		if isOldBundle(man.Bundle) {
			olds = append(olds, man)
		}
	}
	slices.SortStableFunc(olds, func(a, b Manifest) int { return a.Created.Compare(b.Created) })
	titles := m.codexTitles(ctx)
	if titlesFile != "" {
		if err := readTitlesFile(titlesFile, titles); err != nil {
			return err
		}
	}
	plan := map[string]*plannedSnapshot{}
	var order []string
	gens := map[string]int{}
	entries := 0
	for _, man := range olds {
		for _, e := range man.Entries {
			entries++
			key, id := sessionOf(e.Name)
			g := gens[key+"\x00"+e.Name]
			gens[key+"\x00"+e.Name]++
			sk := fmt.Sprintf("%s#%d", key, g)
			p, ok := plan[sk]
			if !ok {
				p = &plannedSnapshot{Snapshot: Snapshot{Key: key, ID: id, Kind: kindOf(e.Name)}, gen: g}
				plan[sk] = p
				order = append(order, sk)
			}
			p.Files = append(p.Files, File{Entry: e.Name, Kind: kindOf(e.Name), Size: e.Size, Modified: e.Modified, SHA256: e.SHA256})
			p.lastOld = man.Bundle
			if man.Created.After(p.created) {
				p.created = man.Created
			}
			p.moves = append(p.moves, [3]string{man.Bundle, e.Name, e.SHA256})
		}
	}
	ixPath, err := m.indexPath()
	if err != nil {
		return err
	}
	ix, err := openIndex(ctx, ixPath)
	if err != nil {
		return err
	}
	defer func() { _ = ix.close() }()
	bases := map[string]string{}
	taken := map[string]bool{}
	names := make(map[string]string, len(order))
	untitled, undated := 0, 0
	for _, sk := range order {
		p := plan[sk]
		base, ok := bases[p.Key]
		if !ok {
			d := m.describe(ctx, ix.db, titles, p.Snapshot)
			if slug(d.Title) == "untitled" {
				untitled++
			}
			if !strings.HasPrefix(p.Key, "files:") && d.Start.Equal(earliest(p.Files)) {
				undated++
			}
			rel, name := bundlePath(p.Key, p.ID, d)
			base = rel + "/" + name
			bases[p.Key] = base
		}
		name := base
		if p.gen > 0 {
			name = fmt.Sprintf("%s-%d", base, p.gen+1)
		}
		for i := 2; taken[name]; i++ {
			name = fmt.Sprintf("%s-x%d", base, i)
		}
		taken[name] = true
		names[sk] = name
	}
	summary := map[string]any{"old_bundles": len(olds), "entries": entries, "sessions": len(bases), "new_bundles": len(order), "untitled": untitled, "dated_by_file_time": undated}
	listPath := filepath.Join(m.Config.DataDir, "migration-plan.txt")
	list := make([]string, 0, len(order))
	for _, sk := range order {
		list = append(list, names[sk])
	}
	slices.Sort(list)
	if err := os.WriteFile(listPath, []byte(strings.Join(list, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	summary["names"] = listPath
	if dry {
		summary["dry_run"] = true
		return writeJSON(out, summary)
	}
	err = m.rec.inTx(ctx, func(tx *sql.Tx) error {
		for _, sk := range order {
			p := plan[sk]
			if _, err := tx.ExecContext(ctx, `INSERT INTO snapshots (snapshot, last_old, created) VALUES (?, ?, ?)`, names[sk], p.lastOld, p.created.UnixNano()); err != nil {
				return err
			}
			for _, mv := range p.moves {
				if _, err := tx.ExecContext(ctx, `INSERT INTO moves (old_bundle, entry, sha256, snapshot) VALUES (?, ?, ?, ?)`, mv[0], mv[1], mv[2], names[sk]); err != nil {
					return err
				}
			}
		}
		_, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES ('migration', 'planned') ON CONFLICT (key) DO UPDATE SET value = excluded.value`)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(out, summary)
}

func earliest(files []File) time.Time {
	var t time.Time
	for _, f := range files {
		if t.IsZero() || f.Modified.Before(t) {
			t = f.Modified
		}
	}
	return t
}

// readTitlesFile reads a saved copy of Codex's threads table, a JSON list of
// {id, name, title, agent_nickname, agent_path}, for sessions whose rows Codex no longer has.
func readTitlesFile(p string, into Titles) error {
	data, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	var rows []struct {
		ID, Name, Title string
		Nick            string `json:"agent_nickname"`
		Agent           string `json:"agent_path"`
	}
	if err := json.Unmarshal(data, &rows); err != nil {
		return err
	}
	for _, r := range rows {
		if _, ok := into[r.ID]; ok {
			continue
		}
		if t := codexTitle(r.Name, r.Title, r.Nick, r.Agent); t != "" {
			into[r.ID] = t
		}
	}
	return nil
}

type moveRow struct{ old, entry, sha, snapshot string }

// migrateCopy publishes the planned bundles not yet published. It reads each
// old bundle once, checks every entry against the old manifest, stages the
// entries of unpublished bundles and publishes each new bundle once its last
// old bundle has been read. It holds the lock one old bundle at a time, so
// passes keep linking in between, and stops at an old bundle's end once
// maxBytes of new bundles have gone out, so a sync client can catch up.
func (m *App) migrateCopy(ctx context.Context, out io.Writer, maxBytes int64) error {
	if ok, err := m.migrating(ctx); err != nil || !ok {
		return errors.Join(err, errors.New("no planned move to copy"))
	}
	stage := filepath.Join(m.Config.DataDir, "tmp", "migrate")
	if err := os.RemoveAll(stage); err != nil {
		return err
	}
	if err := os.MkdirAll(stage, 0o700); err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	open := map[string]*pendingSnap{}
	rows, err := m.rec.db.QueryContext(ctx, `SELECT snapshot, last_old, created FROM snapshots WHERE bundle = ''`)
	if err != nil {
		return err
	}
	for rows.Next() {
		var s, last string
		var created int64
		if err := rows.Scan(&s, &last, &created); err != nil {
			_ = rows.Close()
			return err
		}
		open[s] = &pendingSnap{lastOld: last, created: time.Unix(0, created)}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	if len(open) == 0 {
		_, err := fmt.Fprintln(out, "every planned bundle is published")
		return err
	}
	all, err := manifests(m.Config.ArchiveDir, nil)
	if err != nil {
		return err
	}
	olds := map[string]Manifest{}
	for _, man := range all {
		if isOldBundle(man.Bundle) {
			olds[man.Bundle] = man
		}
	}
	var oldOrder []string
	moves := map[string][]moveRow{}
	mrows, err := m.rec.db.QueryContext(ctx, `SELECT moves.old_bundle, moves.entry, moves.sha256, moves.snapshot FROM moves JOIN snapshots USING (snapshot) WHERE snapshots.bundle = ''`)
	if err != nil {
		return err
	}
	for mrows.Next() {
		var r moveRow
		if err := mrows.Scan(&r.old, &r.entry, &r.sha, &r.snapshot); err != nil {
			_ = mrows.Close()
			return err
		}
		if _, ok := moves[r.old]; !ok {
			oldOrder = append(oldOrder, r.old)
		}
		moves[r.old] = append(moves[r.old], r)
	}
	if err := errors.Join(mrows.Err(), mrows.Close()); err != nil {
		return err
	}
	slices.SortStableFunc(oldOrder, func(a, b string) int { return olds[a].Created.Compare(olds[b].Created) })
	var sent int64
	published := 0
	for _, old := range oldOrder {
		man, ok := olds[old]
		if !ok {
			return fmt.Errorf("old bundle %s has no manifest", old)
		}
		n, bytes, err := m.copyOne(ctx, man, moves[old], open, stage)
		published += n
		sent += bytes
		if err != nil {
			return err
		}
		if maxBytes > 0 && sent >= maxBytes {
			break
		}
	}
	return writeJSON(out, map[string]any{"published": published, "published_bytes": sent, "left": len(open)})
}

type pendingSnap struct {
	lastOld string
	created time.Time
	files   []File
}

// copyOne reads one old bundle under the lock, stages the entries planned
// bundles need from it, each with its recorded mtime, and publishes and
// forgets the bundles it completes.
func (m *App) copyOne(ctx context.Context, man Manifest, rows []moveRow, open map[string]*pendingSnap, stage string) (int, int64, error) {
	unlock, err := m.lock()
	if err != nil {
		return 0, 0, err
	}
	defer unlock()
	want := map[string]moveRow{}
	for _, r := range rows {
		want[r.entry] = r
	}
	recorded := map[string]Entry{}
	for _, e := range man.Entries {
		recorded[e.Name] = e
	}
	path := filepath.Join(m.Config.ArchiveDir, filepath.FromSlash(man.Bundle)+bundleExt)
	err = eachEntry(ctx, path, func(h *tar.Header, r io.Reader) error {
		row, ok := want[h.Name]
		if !ok {
			return nil
		}
		e := recorded[h.Name]
		f, err := os.CreateTemp(stage, "entry-*")
		if err != nil {
			return err
		}
		dest := f.Name()
		sum := sha256.New()
		_, err = io.Copy(io.MultiWriter(f, sum), r)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		if got := hex.EncodeToString(sum.Sum(nil)); got != row.sha || got != e.SHA256 {
			return fmt.Errorf("%s in %s does not match its manifest", h.Name, man.Bundle)
		}
		if err := os.Chtimes(dest, e.Modified, e.Modified); err != nil {
			return err
		}
		open[row.snapshot].files = append(open[row.snapshot].files, File{Entry: h.Name, Path: dest, Kind: kindOf(h.Name), Size: e.Size, Modified: e.Modified, SHA256: e.SHA256})
		delete(want, h.Name)
		return nil
	})
	if err != nil {
		return 0, 0, err
	}
	if len(want) > 0 {
		return 0, 0, fmt.Errorf("%s is missing %d planned entries", man.Bundle, len(want))
	}
	published := 0
	var sent int64
	snaps := map[string]bool{}
	for _, r := range rows {
		snaps[r.snapshot] = true
	}
	for snap := range snaps {
		p := open[snap]
		if p.lastOld != man.Bundle {
			continue
		}
		bytes, err := m.publishSnapshot(ctx, snap, p)
		if err != nil {
			return published, sent, err
		}
		for _, f := range p.files {
			_ = os.Remove(f.Path)
		}
		delete(open, snap)
		published++
		sent += bytes
	}
	return published, sent, nil
}

// publishSnapshot builds one planned bundle from its staged files, checks
// that every entry kept its recorded bytes and mtime, publishes it and notes
// where it went.
func (m *App) publishSnapshot(ctx context.Context, snap string, p *pendingSnap) (int64, error) {
	slices.SortFunc(p.files, func(a, b File) int { return strings.Compare(a.Entry, b.Entry) })
	work := filepath.Join(m.Config.DataDir, "tmp", "migrate-bundle.tar.zst")
	defer func() { _ = os.Remove(work) }()
	man, err := writeBundle(ctx, work, p.files)
	if err != nil {
		return 0, err
	}
	if len(man.Entries) != len(p.files) {
		return 0, fmt.Errorf("%s: %d of %d entries", snap, len(man.Entries), len(p.files))
	}
	for i, e := range man.Entries {
		f := p.files[i]
		if e.Name != f.Entry || e.SHA256 != f.SHA256 || e.Size != f.Size || !e.Modified.Equal(f.Modified) {
			return 0, fmt.Errorf("%s: %s changed on the way", snap, f.Entry)
		}
	}
	if err := verifyBundle(ctx, work, man); err != nil {
		return 0, err
	}
	rel, name := filepath.ToSlash(filepath.Dir(snap)), filepath.Base(snap)
	if _, err := publish(ctx, work, m.Config.ArchiveDir, rel, name, p.created, &man); err != nil {
		return 0, err
	}
	if _, err := m.rec.db.ExecContext(ctx, `UPDATE snapshots SET bundle = ? WHERE snapshot = ?`, man.Bundle, snap); err != nil {
		return 0, err
	}
	return man.Bytes, nil
}

// migrateCheck checks the move from the archive alone, not from the plan:
// every new bundle reads back whole against its manifest, and every file of
// every old manifest is in a new bundle under the same name with the same
// bytes, size and mtime.
func (m *App) migrateCheck(ctx context.Context, out io.Writer) error {
	all, err := manifests(m.Config.ArchiveDir, nil)
	if err != nil {
		return err
	}
	type key struct{ name, sha string }
	have := map[key]Entry{}
	news, oldEntries, missing, failed := 0, 0, 0, 0
	for _, man := range all {
		if isOldBundle(man.Bundle) {
			continue
		}
		news++
		if err := checkPublished(ctx, filepath.Join(m.Config.ArchiveDir, filepath.FromSlash(man.Bundle)+bundleExt), man); err != nil {
			failed++
			_, _ = fmt.Fprintf(out, "FAIL %s: %v\n", man.Bundle, err)
			continue
		}
		for _, e := range man.Entries {
			have[key{e.Name, e.SHA256}] = e
		}
	}
	for _, man := range all {
		if !isOldBundle(man.Bundle) {
			continue
		}
		for _, e := range man.Entries {
			oldEntries++
			got, ok := have[key{e.Name, e.SHA256}]
			if !ok || got.Size != e.Size || !got.Modified.Equal(e.Modified) {
				missing++
				if missing <= 20 {
					_, _ = fmt.Fprintf(out, "MISSING %s %s from %s\n", e.Name, e.SHA256[:12], man.Bundle)
				}
			}
		}
	}
	if err := writeJSON(out, map[string]int{"new_bundles": news, "failed": failed, "old_entries": oldEntries, "missing": missing}); err != nil {
		return err
	}
	if failed > 0 || missing > 0 {
		return errCheck
	}
	return nil
}

// migrateSwitch points every record row at the new bundle holding its bytes,
// once every planned bundle is published and the check passes. Archive
// times stay as they were, so no kept link is released sooner than before.
func (m *App) migrateSwitch(ctx context.Context, out io.Writer) error {
	if ok, err := m.migrating(ctx); err != nil || !ok {
		return errors.Join(err, errors.New("no planned move to switch"))
	}
	var left int
	if err := m.rec.db.QueryRowContext(ctx, `SELECT count(*) FROM snapshots WHERE bundle = ''`).Scan(&left); err != nil {
		return err
	}
	if left > 0 {
		return fmt.Errorf("%d planned bundles are not published yet", left)
	}
	if err := m.migrateCheck(ctx, io.Discard); err != nil {
		return fmt.Errorf("check failed, run migrate check: %w", err)
	}
	unlock, err := m.lock()
	if err != nil {
		return err
	}
	defer unlock()
	var moved, unmatched int64
	err = m.rec.inTx(ctx, func(tx *sql.Tx) error {
		// A row matched by bytes (a moved Codex file) points at the bundle
		// that holds them under another name, so match on bytes, preferring
		// the same name.
		res, err := tx.ExecContext(ctx, `UPDATE files SET bundle = (
			SELECT s.bundle FROM moves mv JOIN snapshots s USING (snapshot)
			WHERE mv.old_bundle = files.bundle AND mv.sha256 = files.sha256
			ORDER BY mv.entry = files.entry DESC, s.bundle LIMIT 1)
			WHERE bundle IN (SELECT old_bundle FROM moves)`)
		if err != nil {
			return err
		}
		moved, _ = res.RowsAffected()
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM files WHERE bundle IS NULL OR bundle IN (SELECT old_bundle FROM moves)`).Scan(&unmatched); err != nil {
			return err
		}
		if unmatched > 0 {
			return fmt.Errorf("%d record rows have no new bundle", unmatched)
		}
		_, err = tx.ExecContext(ctx, `UPDATE meta SET value = 'switched' WHERE key = 'migration'`)
		return err
	})
	if err != nil {
		return err
	}
	return writeJSON(out, map[string]int64{"rows_moved": moved})
}
