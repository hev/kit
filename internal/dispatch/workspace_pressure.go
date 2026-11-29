package dispatch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/hev/kit/internal/platformops"
)

const (
	workspaceSlotIdleAge = 7 * 24 * time.Hour
	workspaceSlotRoot    = ".hev/workspace-slots"
)

// WorkspaceSlotOptions controls slot eviction and Cargo cache pruning.
type WorkspaceSlotOptions struct {
	Now            time.Time
	CacheOlderThan time.Duration
	DryRun         bool
	UnderPressure  func() (bool, error)
}

// CleanWorkspaceSlots visits slots oldest first. It prunes Cargo caches under
// the lease lock and evicts slots past the GC idle age or under continued pressure.
func CleanWorkspaceSlots(ctx context.Context, home string, opts WorkspaceSlotOptions) (int, []PrunedCache, error) {
	homeRoot, err := os.OpenRoot(home)
	if err != nil {
		return 0, nil, errors.New("cannot open home for workspace slot cleanup")
	}
	defer homeRoot.Close()
	for _, path := range []string{".hev", workspaceSlotRoot} {
		info, err := homeRoot.Lstat(path)
		if os.IsNotExist(err) {
			return 0, nil, nil
		}
		if err != nil || !info.IsDir() {
			return 0, nil, errors.New("cannot inspect workspace slot root")
		}
	}
	root, err := homeRoot.OpenRoot(workspaceSlotRoot)
	if err != nil {
		return 0, nil, errors.New("cannot open workspace slot root")
	}
	defer root.Close()
	pools, err := fs.ReadDir(root.FS(), ".")
	if err != nil {
		return 0, nil, errors.New("cannot list workspace slot pools")
	}
	type candidate struct {
		path string
		mod  time.Time
	}
	var slots []candidate
	for _, pool := range pools {
		if err := ctx.Err(); err != nil {
			return 0, nil, err
		}
		if !pool.IsDir() {
			continue
		}
		entries, err := fs.ReadDir(root.FS(), pool.Name())
		if err != nil {
			return 0, nil, errors.New("cannot list workspace slots")
		}
		for _, entry := range entries {
			if !isWorkspaceSlot(entry) {
				continue
			}
			if info, err := entry.Info(); err == nil && info.IsDir() {
				slots = append(slots, candidate{filepath.Join(pool.Name(), entry.Name()), info.ModTime()})
			}
		}
	}
	sort.SliceStable(slots, func(i, j int) bool { return slots[i].mod.Before(slots[j].mod) })
	var removed int
	var caches []PrunedCache
	var cleanupErr error
	for _, slot := range slots {
		if err := ctx.Err(); err != nil {
			return removed, caches, errors.Join(cleanupErr, err)
		}
		pressure, err := slotPressure(opts)
		if err != nil {
			return removed, caches, errors.Join(cleanupErr, err)
		}
		idle := opts.Now.Sub(slot.mod)
		evict := idle > workspaceSlotIdleAge
		prune := opts.CacheOlderThan > 0 && (idle >= opts.CacheOlderThan || pressure)
		if !evict && !prune && !pressure {
			continue
		}
		evicted, pruned, err := cleanWorkspaceSlot(ctx, root, slot.path, slot.mod, opts, prune, evict, pressure)
		caches = append(caches, pruned...)
		if err != nil && cleanupErr == nil {
			cleanupErr = err
		}
		if evicted {
			removed++
		}
	}
	return removed, caches, cleanupErr
}

func slotPressure(opts WorkspaceSlotOptions) (bool, error) {
	if opts.UnderPressure == nil {
		return false, nil
	}
	pressure, err := opts.UnderPressure()
	if err != nil {
		return false, errors.New("could not recheck workspace slot disk space")
	}
	return pressure, nil
}

func cleanWorkspaceSlot(ctx context.Context, root *os.Root, path string, modified time.Time, opts WorkspaceSlotOptions, prune, evict, pressure bool) (bool, []PrunedCache, error) {
	pool, slot := filepath.Split(path)
	pool = filepath.Clean(pool)
	poolInfo, err := root.Lstat(pool)
	if os.IsNotExist(err) || (err == nil && !poolInfo.IsDir()) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, errors.New("cannot inspect workspace slot pool")
	}
	root, err = root.OpenRoot(pool)
	if err != nil {
		return false, nil, errors.New("cannot open workspace slot pool")
	}
	defer root.Close()
	if info, err := root.Stat("."); err != nil || !os.SameFile(poolInfo, info) {
		return false, nil, errors.New("workspace slot pool changed during cleanup")
	}
	lockPath := slot + ".lock"
	if info, err := root.Lstat(lockPath); (err == nil && !info.Mode().IsRegular()) || (err != nil && !os.IsNotExist(err)) {
		return false, nil, errors.New("cannot inspect workspace slot lock")
	}
	flags := os.O_RDWR
	if !opts.DryRun {
		flags |= os.O_CREATE
	}
	lock, err := root.OpenFile(lockPath, flags, 0600)
	if err == nil {
		defer lock.Close()
		info, statErr := root.Lstat(lockPath)
		opened, openErr := lock.Stat()
		if statErr != nil || openErr != nil || !info.Mode().IsRegular() || !os.SameFile(info, opened) {
			return false, nil, errors.New("workspace slot lock changed during cleanup")
		}
		if err := platformops.LockFile(lock, true); err != nil {
			if platformops.IsLockBusy(err) {
				return false, nil, nil
			}
			return false, nil, errors.New("cannot lock workspace slot for cleanup")
		}
	} else if !opts.DryRun || !os.IsNotExist(err) {
		return false, nil, errors.New("cannot open workspace slot lock")
	}

	info, err := root.Lstat(slot)
	// A lease may have completed since enumeration and refreshed the slot.
	if err != nil || !info.IsDir() || !info.ModTime().Equal(modified) {
		return false, nil, nil
	}
	var caches []PrunedCache
	var cacheErr error
	if prune {
		for _, name := range []string{"cargo-target", "target"} {
			path := filepath.Join(slot, name)
			cache, err := pruneBuildCache(ctx, root, path, filepath.ToSlash(filepath.Join(workspaceSlotRoot, pool, path)), opts.DryRun)
			if err != nil && cacheErr == nil {
				cacheErr = err
			}
			if cache != nil {
				caches = append(caches, *cache)
			}
		}
		if !opts.DryRun && len(caches) > 0 {
			// Cache removal should not make an idle slot look newly leased.
			if err := root.Chtimes(slot, modified, modified); err != nil && cacheErr == nil {
				cacheErr = errors.New("cannot preserve workspace slot idle timestamp")
			}
			if pressure && !evict {
				pressure, err = slotPressure(opts)
				if err != nil {
					return false, caches, errors.Join(cacheErr, err)
				}
			}
		}
	}
	if !evict && !pressure {
		return false, caches, cacheErr
	}
	if err := ctx.Err(); err != nil {
		return false, caches, errors.Join(cacheErr, err)
	}
	if !opts.DryRun {
		if err := root.RemoveAll(slot); err != nil {
			return false, caches, errors.Join(cacheErr, errors.New("cannot remove idle workspace slot"))
		}
	}
	return true, caches, cacheErr
}
