package backend

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/taigrr/crush/internal/db"
	"github.com/taigrr/crush/internal/registry"
	"github.com/taigrr/crush/internal/swarm"
)

const (
	// nameIndexInterval is how often detached workspaces are re-checked
	// for session changes. Unchanged databases cost one stat per file.
	nameIndexInterval = 15 * time.Second
	// nameIndexParallel bounds concurrent database reads.
	nameIndexParallel = 8
)

// nameIndex keeps the swarm identity (id, color, animal) of every session
// in every detached workspace in memory, so resolving an address does not
// read every database on the request path. Only names are held, never
// the sessions or workspaces themselves.
type nameIndex struct {
	mu   sync.RWMutex
	dirs map[string]nameDir
	// dirty holds data directories whose names may be stale (a workspace
	// was just torn down); lookups re-read them before matching.
	dirty map[string]struct{}
	// gen counts markNameDirDirty calls per directory, so a read that
	// began before a mark never clears it or overwrites newer names.
	gen   map[string]uint64
	guard stallGuard
	// refreshMu serializes full refreshes.
	refreshMu sync.Mutex
}

type nameDir struct {
	root    string
	stamp   string
	entries []nameEntry
}

type nameEntry struct {
	id, color, animal, ownerNode string
	archived                     bool
}

func indexable(id string) bool {
	return !strings.HasPrefix(id, "title-") && !strings.Contains(id, "$$")
}

// detachedEntries lists registry entries that are not attached here,
// deduplicated by data directory.
func (b *Backend) detachedEntries() []registry.Entry {
	if b.registry == nil {
		return nil
	}
	entries, err := b.registry.List()
	if err != nil {
		slog.Debug("Failed to list registry for name index", "error", err)
		return nil
	}
	seen := make(map[string]struct{})
	for _, ws := range b.workspaces.Seq2() {
		if ws.Cfg != nil {
			seen[pathKey(ws.Cfg.Config().Options.DataDirectory)] = struct{}{}
		}
	}
	var out []registry.Entry
	for _, entry := range entries {
		if entry.Root == "" || entry.DataDir == "" {
			continue
		}
		b.mu.Lock()
		_, attached := b.pathIndex[registry.CanonicalPath(entry.Root)]
		b.mu.Unlock()
		if attached {
			continue
		}
		dd := pathKey(entry.DataDir)
		if _, dup := seen[dd]; dup {
			continue
		}
		seen[dd] = struct{}{}
		out = append(out, entry)
	}
	return out
}

// refreshNameDirs re-reads the given data directories concurrently.
func (b *Backend) refreshNameDirs(ctx context.Context, entries []registry.Entry, force bool) {
	sem := make(chan struct{}, nameIndexParallel)
	var wg sync.WaitGroup
	for _, entry := range entries {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return
		}
		wg.Go(func() {
			defer func() { <-sem }()
			b.refreshNameDir(ctx, entry.Root, entry.DataDir, force)
		})
	}
	wg.Wait()
}

// refreshNameIndex re-reads every detached workspace whose database
// changed since the last pass and drops workspaces that are attached or
// gone.
func (b *Backend) refreshNameIndex(ctx context.Context) {
	idx := &b.names
	idx.refreshMu.Lock()
	defer idx.refreshMu.Unlock()
	entries := b.detachedEntries()
	b.refreshNameDirs(ctx, entries, false)
	keep := make(map[string]struct{}, len(entries))
	for _, e := range entries {
		keep[pathKey(e.DataDir)] = struct{}{}
	}
	idx.mu.Lock()
	for dd := range idx.dirs {
		if _, ok := keep[dd]; !ok {
			delete(idx.dirs, dd)
		}
	}
	idx.mu.Unlock()
}

// refreshNameDir re-reads one detached data directory when its database
// changed (always, with force). A failed read keeps the previous names
// and leaves the directory dirty.
//
// A read whose directory was marked dirty mid-read is retried: a lookup
// racing a workspace teardown (which marks the directory dirty only after
// shutting the workspace down) would otherwise discard its read and miss
// the just-detached sessions entirely.
func (b *Backend) refreshNameDir(ctx context.Context, root, dataDir string, force bool) {
	for range nameDirReadAttempts {
		if b.refreshNameDirOnce(ctx, root, dataDir, force) {
			return
		}
	}
}

// nameDirReadAttempts bounds refreshNameDir's retries when concurrent
// dirty marks keep invalidating its reads.
const nameDirReadAttempts = 3

// refreshNameDirOnce performs one read for refreshNameDir. It reports
// false only when the read was discarded because the directory was marked
// dirty while it ran.
func (b *Backend) refreshNameDirOnce(ctx context.Context, root, dataDir string, force bool) bool {
	idx := &b.names
	dd := pathKey(dataDir)
	type read struct {
		stamp   string
		peeked  []db.PeekedSession
		changed bool
	}
	idx.mu.RLock()
	prev, had := idx.dirs[dd]
	startGen := idx.gen[dd]
	idx.mu.RUnlock()
	r, err := guarded(ctx, &idx.guard, filepath.Clean(dataDir), func(ctx context.Context) (read, error) {
		stamp := dbStamp(dataDir)
		if !force && had && prev.stamp == stamp && prev.root == root {
			return read{stamp: stamp}, nil
		}
		peeked, err := db.PeekSessionsWithArchived(ctx, dataDir)
		return read{stamp: stamp, peeked: peeked, changed: true}, err
	})
	if err != nil {
		slog.Warn("Failed to index session names", "root", root, "error", err)
		return true
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if idx.gen[dd] != startGen {
		// Marked dirty mid-read: these names may predate the mark.
		return false
	}
	if force {
		delete(idx.dirty, dd)
	}
	if !r.changed {
		return true
	}
	dir := nameDir{root: root, stamp: r.stamp}
	for _, s := range r.peeked {
		if !indexable(s.ID) {
			continue
		}
		dir.entries = append(dir.entries, nameEntry{
			id: s.ID, color: s.Color, animal: s.Animal,
			ownerNode: s.OwnerNode, archived: s.Archived,
		})
	}
	if idx.dirs == nil {
		idx.dirs = make(map[string]nameDir)
	}
	idx.dirs[dd] = dir
	return true
}

// markNameDirDirty flags dataDir for a re-read before the next lookup.
func (b *Backend) markNameDirDirty(dataDir string) {
	b.names.mu.Lock()
	if b.names.dirty == nil {
		b.names.dirty = make(map[string]struct{})
	}
	if b.names.gen == nil {
		b.names.gen = make(map[string]uint64)
	}
	dd := pathKey(dataDir)
	b.names.dirty[dd] = struct{}{}
	b.names.gen[dd]++
	b.names.mu.Unlock()
}

// lookupNameIndex resolves addr against the names of detached
// workspaces. Directories never indexed, marked dirty, or whose database
// files changed (one stat each) are read first, so a just-detached
// workspace or a session written by another process is never missed;
// everything else is answered from memory.
func (b *Backend) lookupNameIndex(ctx context.Context, addr swarm.Address) []SwarmLookupResult {
	entries := b.detachedEntries()
	var stale []registry.Entry
	b.names.mu.RLock()
	for _, e := range entries {
		dd := pathKey(e.DataDir)
		dir, known := b.names.dirs[dd]
		_, dirty := b.names.dirty[dd]
		if !known || dirty || dir.stamp != dbStamp(e.DataDir) {
			stale = append(stale, e)
		}
	}
	b.names.mu.RUnlock()
	b.refreshNameDirs(ctx, stale, true)

	var out []SwarmLookupResult
	b.names.mu.RLock()
	defer b.names.mu.RUnlock()
	for _, e := range entries {
		dir, ok := b.names.dirs[pathKey(e.DataDir)]
		if !ok {
			continue
		}
		for _, n := range dir.entries {
			if !b.ownedHere(n.ownerNode) {
				continue
			}
			if addr.SessionID != "" {
				if n.id != addr.SessionID {
					continue
				}
			} else if !addr.MatchesColorAnimal(n.color, n.animal, n.id) {
				continue
			}
			out = append(out, SwarmLookupResult{
				SessionID:     n.id,
				Color:         n.color,
				Animal:        n.animal,
				WorkspaceRoot: e.Root,
				Archived:      n.archived,
			})
		}
	}
	return out
}

// runNameIndex keeps the name index fresh until ctx ends.
func (b *Backend) runNameIndex(ctx context.Context) {
	b.refreshNameIndex(ctx)
	tick := time.NewTicker(nameIndexInterval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			b.refreshNameIndex(ctx)
		}
	}
}
