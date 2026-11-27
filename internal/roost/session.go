package roost

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/reclusive-raven/roost/internal/redact"
)

var uuidPattern = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// homePrefix is the start of a Claude project folder under a home folder,
// -Users-name-, which says nothing in a name.
var homePrefix = regexp.MustCompile(`^-(Users|home)-[^-]+-`)

// slugLimit caps the title part of a bundle name, in bytes.
const slugLimit = 48

// sessionOf is the session an archive entry belongs to. A Claude session is
// its transcript and everything named after it (subagents, tool results,
// sidecar files); a Codex session is one rollout. A file outside any session,
// such as a Claude project's memory/, belongs to its project instead. id is
// the session's id, or for project files the project folder.
func sessionOf(entry string) (key, id string) {
	parts := strings.Split(entry, "/")
	if parts[0] == "claude" && len(parts) >= 4 {
		first := parts[3]
		if len(first) >= 36 && uuidPattern.MatchString(first[:36]) {
			return "claude:" + first[:36], first[:36]
		}
		if len(parts) == 4 && isTranscript(first) {
			return "claude:" + idOf(first), idOf(first)
		}
		return "files:" + strings.Join(parts[:3], "/"), parts[2]
	}
	if ids := uuidPattern.FindAllString(path.Base(entry), -1); len(ids) > 0 {
		return parts[0] + ":" + ids[len(ids)-1], ids[len(ids)-1]
	}
	if isTranscript(entry) {
		return parts[0] + ":" + idOf(entry), idOf(entry)
	}
	return "files:" + path.Dir(entry), path.Base(path.Dir(entry))
}

// Snapshot is the files of one session published together.
type Snapshot struct {
	Key, ID, Kind string
	Files         []File
}

// sessions groups pending files by session, oldest first, leaving out
// sessions with a file still in use, so a session is published whole.
func sessions(pending []File, busy map[string]bool) []Snapshot {
	var out []Snapshot
	at := map[string]int{}
	for _, f := range pending {
		key, id := sessionOf(f.Entry)
		if busy[key] {
			continue
		}
		i, ok := at[key]
		if !ok {
			i = len(out)
			at[key] = i
			out = append(out, Snapshot{Key: key, ID: id, Kind: kindOf(f.Entry)})
		}
		out[i].Files = append(out[i].Files, f)
	}
	return out
}

// Described is what a bundle name says about a session.
type Described struct {
	Start time.Time
	Title string
}

// bundlePath is a session's folder and name in the archive:
// YYYY/MM/DD and YYYY-MM-DDTHHMM-title-id (the id's last 8 characters), in local time at the session's
// start. Project files are named files-<project> and dated by start too.
func bundlePath(key, id string, d Described) (rel, name string) {
	t := d.Start.Local()
	short := id
	title := d.Title
	if strings.HasPrefix(key, "files:") {
		sum := sha256.Sum256([]byte(key))
		short, title = hex.EncodeToString(sum[:4]), "files "+homePrefix.ReplaceAllString(id, "")
	} else if len(short) > 8 {
		// The end, not the start: Codex ids lead with the time, so their
		// first characters repeat within a minute.
		short = short[len(short)-8:]
	}
	return t.Format("2006/01/02"), t.Format("2006-01-02T1504") + "-" + slug(title) + "-" + slug(short)
}

// slug is a title as a file name: redacted, lower case ASCII letters and
// digits joined by dashes, cut at a dash near slugLimit.
func slug(s string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(redact.Text(s)) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if dash && b.Len() > 0 {
				b.WriteByte('-')
			}
			b.WriteRune(r)
			dash = false
			continue
		}
		dash = true
	}
	out := b.String()
	if len(out) > slugLimit {
		out = out[:slugLimit]
		if i := strings.LastIndexByte(out, '-'); i > slugLimit/2 {
			out = out[:i]
		}
		out = strings.TrimRight(out, "-")
	}
	if out == "" {
		return "untitled"
	}
	return out
}

// Titles are names people gave sessions, by session id. Codex keeps them in
// its state database rather than the rollout.
type Titles map[string]string

// codexTitles reads each Codex source's state database, preferring a name
// someone set over the title Codex made. A database it cannot read is
// skipped: a name then falls back to the session's first prompt.
func (m *App) codexTitles(ctx context.Context) Titles {
	out := Titles{}
	for _, src := range m.Config.Sources {
		if src.Kind != "codex" {
			continue
		}
		matches, _ := filepath.Glob(filepath.Join(filepath.Dir(src.Dir), "state_*.sqlite"))
		for _, p := range matches {
			if err := readCodexTitles(ctx, p, out); err != nil {
				m.Log.Warn("codex titles unreadable", "path", p, "err", err)
			}
		}
	}
	return out
}

func readCodexTitles(ctx context.Context, p string, into Titles) error {
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro&_pragma=busy_timeout(5000)")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	rows, err := db.QueryContext(ctx, `SELECT id, COALESCE(name, ''), title, COALESCE(agent_nickname, ''), COALESCE(agent_path, '') FROM threads`)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, name, title, nick, agent string
		if err := rows.Scan(&id, &name, &title, &nick, &agent); err != nil {
			return err
		}
		if t := codexTitle(name, title, nick, agent); t != "" {
			into[id] = t
		}
	}
	return rows.Err()
}

// codexTitle is a Codex session's name: one someone set, else the one Codex
// made, else for a subagent, which has neither, its path and nickname.
func codexTitle(name, title, nick, agent string) string {
	switch {
	case name != "":
		return name
	case title != "":
		return title
	case nick != "" || agent != "":
		return strings.TrimSpace("subagent " + path.Base(agent) + " " + nick)
	}
	return ""
}

// describe finds a session's start and title: from the index, else from its
// main transcript on disk, else from its files' times. Codex names win over
// a first prompt.
func (m *App) describe(ctx context.Context, ix *sql.DB, titles Titles, s Snapshot) Described {
	var d Described
	if ix != nil && !strings.HasPrefix(s.Key, "files:") {
		var started string
		err := ix.QueryRowContext(ctx, `SELECT started, title FROM sessions WHERE kind = ? AND (session = ? OR session LIKE '%-' || ?)
			ORDER BY started = '', started LIMIT 1`, s.Kind, s.ID, s.ID).Scan(&started, &d.Title)
		if err == nil {
			d.Start, _ = time.Parse(time.RFC3339Nano, started)
		} else if !errors.Is(err, sql.ErrNoRows) {
			m.Log.Warn("index lookup failed", "err", err)
		}
	}
	if d.Start.IsZero() && !strings.HasPrefix(s.Key, "files:") {
		for _, f := range mainFirst(s.Files) {
			t, err := parseFile(f)
			if err == nil && t.Started != "" {
				d.Start, _ = time.Parse(time.RFC3339Nano, t.Started)
				if d.Title == "" {
					d.Title = t.Title
				}
				break
			}
		}
	}
	if t := titles[s.ID]; t != "" {
		d.Title = t
	}
	if d.Start.IsZero() {
		d.Start = codexStamp(s.Files)
	}
	if d.Start.IsZero() {
		for _, f := range s.Files {
			if d.Start.IsZero() || f.Modified.Before(d.Start) {
				d.Start = f.Modified
			}
		}
	}
	return d
}

// mainFirst is a session's transcripts, its own before its subagents'.
func mainFirst(files []File) []File {
	var out []File
	for _, f := range files {
		if isTranscript(f.Entry) {
			out = append(out, f)
		}
	}
	slices.SortStableFunc(out, func(a, b File) int { return strings.Count(a.Entry, "/") - strings.Count(b.Entry, "/") })
	return out
}

func parseFile(f File) (Transcript, error) {
	in, err := os.Open(f.Path)
	if err != nil {
		return Transcript{}, err
	}
	defer func() { _ = in.Close() }()
	return parse(in, f.Entry, f.Kind)
}

// codexStamp reads the local start time Codex puts in a rollout's name,
// rollout-2026-11-27T23-51-08-<id>.jsonl.
func codexStamp(files []File) time.Time {
	for _, f := range files {
		base := path.Base(f.Entry)
		if !strings.HasPrefix(base, "rollout-") || len(base) < 27 {
			continue
		}
		if t, err := time.ParseInLocation("2006-01-02T15-04-05", base[8:27], time.Local); err == nil {
			return t
		}
	}
	return time.Time{}
}
