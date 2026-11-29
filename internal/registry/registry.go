// Package registry maintains a small, global, cross-workspace index of the
// workspace roots Crush has used, so a freshly started instance (or the
// shared server on startup) can enumerate previously used workspaces and
// where their databases live — without needing any of them attached.
//
// This is the ONLY global state Crush persists about workspaces. Sessions
// themselves are NOT tracked here: they are derived by reading each
// workspace's own SQLite database (.crush/crush.db), which is the single
// source of truth for titles, history, working directories, and read/
// unread state.
//
// The store is a flat JSONL file: one JSON record per line, append-only on
// writes, deduplicated by workspace root on read (last record wins).
// Compact rewrites the file to drop superseded entries.
package registry

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/taigrr/crush/internal/config"
)

// Entry records a workspace root Crush has used.
type Entry struct {
	// Root is the resolved project root whose .crush directory holds the
	// workspace's session database.
	Root string `json:"root"`
	// DataDir is the resolved data directory (the .crush directory) for the
	// workspace, so the database can be located without re-deriving it.
	DataDir string `json:"data_dir"`
	// LastUsed is the unix time this workspace was last recorded, used to
	// order the picker most-recent first.
	LastUsed int64 `json:"last_used"`
}

// Store is a concurrency-safe handle to the global workspace registry file.
type Store struct {
	path string
	mu   sync.Mutex
	// cached is the last deduplicated listing, valid while the file's
	// stat matches cachedStat. Other processes append to the file too,
	// so the stat (not just our own writes) gates reuse.
	cached     []Entry
	cachedStat fileStat
}

type fileStat struct {
	size    int64
	modTime time.Time
	ok      bool
}

func statFile(path string) fileStat {
	fi, err := os.Stat(path)
	if err != nil {
		return fileStat{}
	}
	return fileStat{size: fi.Size(), modTime: fi.ModTime(), ok: true}
}

// defaultPath returns the location of the global registry file, alongside
// the global data config in the user's data directory.
func defaultPath() string {
	return filepath.Join(filepath.Dir(config.GlobalConfigData()), "workspaces.jsonl")
}

// New returns a Store backed by the default global registry path.
func New() *Store {
	return &Store{path: defaultPath()}
}

// NewWithPath returns a Store backed by an explicit path (for tests).
func NewWithPath(path string) *Store {
	return &Store{path: path}
}

// Add appends an entry for a workspace. Repeated calls for the same root
// are safe: List deduplicates by root, keeping the most recent record. An
// empty Root is ignored.
func (s *Store) Add(e Entry) error {
	if e.Root == "" {
		return nil
	}
	e = canonicalEntry(e, nil)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cached = nil

	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()

	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		return err
	}
	return nil
}

// List returns the deduplicated set of workspace entries, most-recent
// record per root winning, ordered most-recently-used first. A missing
// file yields an empty slice.
func (s *Store) List() ([]Entry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := statFile(s.path)
	if st.ok && s.cached != nil && st == s.cachedStat {
		return slices.Clone(s.cached), nil
	}
	entries, err := s.listLocked()
	if err != nil {
		s.cached = nil
		return nil, err
	}
	if st.ok {
		s.cached, s.cachedStat = slices.Clone(entries), st
	}
	return entries, nil
}

func (s *Store) listLocked() ([]Entry, error) {
	f, err := os.Open(s.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return []Entry{}, nil
		}
		return nil, err
	}
	defer f.Close()

	byRoot := make(map[string]Entry)
	memo := make(map[string]string)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for sc.Scan() {
		line := sc.Bytes()
		if len(line) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(line, &e); err != nil {
			// Skip malformed lines rather than failing the whole read.
			continue
		}
		if e.Root == "" {
			continue
		}
		e = canonicalEntry(e, memo)
		// Last record wins; keep the max LastUsed so re-adds never move a
		// workspace backwards in time.
		if prev, ok := byRoot[e.Root]; ok && prev.LastUsed > e.LastUsed {
			e.LastUsed = prev.LastUsed
		}
		byRoot[e.Root] = e
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}

	out := make([]Entry, 0, len(byRoot))
	for _, e := range byRoot {
		out = append(out, e)
	}
	// Most-recently-used first; stable tiebreak on root for determinism.
	sortByLastUsedDesc(out)
	return out, nil
}

// Compact rewrites the file with only the deduplicated entries, dropping
// superseded records. Safe to call periodically to bound file growth.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	s.cached = nil
	entries, err := s.listLocked()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(s.path), "workspaces-*.jsonl.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	w := bufio.NewWriter(tmp)
	for _, e := range entries {
		line, err := json.Marshal(e)
		if err != nil {
			tmp.Close()
			return err
		}
		if _, err := w.Write(append(line, '\n')); err != nil {
			tmp.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, s.path)
}

// CanonicalPath returns the absolute, cleaned, symlink-resolved form of
// absolute p, so one directory reached through different spellings (for example
// a symlinked parent) always yields the same key. When p does not exist,
// its deepest existing ancestor is resolved and the remainder re-joined.
func CanonicalPath(p string) string {
	if p == "" {
		return ""
	}
	// Non-absolute input (including drive-less "/x" on Windows) is
	// returned untouched: resolving it against the process cwd or
	// current drive would invent a root the caller never named.
	if !filepath.IsAbs(p) {
		return p
	}
	abs := filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved
	}
	var rest []string
	dir := abs
	for {
		parent := filepath.Dir(dir)
		rest = append(rest, filepath.Base(dir))
		if parent == dir {
			return abs
		}
		dir = parent
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			slices.Reverse(rest)
			return filepath.Join(append([]string{resolved}, rest...)...)
		}
	}
}

func canonicalEntry(e Entry, memo map[string]string) Entry {
	canon := func(p string) string {
		if p == "" {
			return ""
		}
		if memo != nil {
			if c, ok := memo[p]; ok {
				return c
			}
		}
		c := CanonicalPath(p)
		if memo != nil {
			memo[p] = c
		}
		return c
	}
	e.Root = canon(e.Root)
	e.DataDir = canon(e.DataDir)
	return e
}

func sortByLastUsedDesc(entries []Entry) {
	slices.SortFunc(entries, func(a, b Entry) int {
		if c := cmp.Compare(b.LastUsed, a.LastUsed); c != 0 {
			return c
		}
		return strings.Compare(a.Root, b.Root)
	})
}

// Path returns the registry file's location.
func (s *Store) Path() string {
	return s.path
}
