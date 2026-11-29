package dispatch

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
)

// PrunedCache describes a removed (or dry-run candidate) cache. Path is relative
// to HOME, and BytesFreed estimates the logical size of its regular files.
type PrunedCache struct {
	Path       string `json:"path"`
	BytesFreed int64  `json:"bytes_freed"`
}

func pruneBuildCache(ctx context.Context, root *os.Root, path, label string, dryRun bool) (*PrunedCache, error) {
	info, err := root.Lstat(path)
	if os.IsNotExist(err) || (err == nil && !info.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot inspect Rust build cache")
	}
	cache, err := root.OpenRoot(path)
	if err != nil {
		return nil, errors.New("cannot open Rust build cache")
	}
	var size int64
	entries := 0
	err = fs.WalkDir(cache.FS(), ".", func(path string, entry fs.DirEntry, err error) error {
		entries++
		if err != nil || ctx.Err() != nil || entries > 200000 {
			return errors.New("cannot finish Rust build cache scan")
		}
		if entry.Type().IsRegular() {
			info, err := entry.Info()
			if err != nil {
				return err
			}
			size += info.Size()
		}
		return nil
	})
	cache.Close()
	if err != nil || ctx.Err() != nil {
		return nil, errors.New("cannot finish Rust build cache scan within cleanup limits")
	}
	// RemoveAll is rooted and does not dereference links inside the cache.
	if !dryRun {
		if err := root.RemoveAll(path); err != nil {
			return nil, errors.New("cannot remove Rust build cache")
		}
	}
	return &PrunedCache{Path: label, BytesFreed: size}, nil
}

func pruneCheckoutCache(ctx context.Context, home, dir string, dryRun bool) (*PrunedCache, error) {
	wt := filepath.Join(dir, "wt")
	resolved, err := workspaceHomePath(home, wt)
	if err != nil || resolved != wt {
		return nil, nil
	}
	root, err := os.OpenRoot(wt)
	if err != nil {
		return nil, errors.New("cannot open checkout for Rust cache cleanup")
	}
	defer root.Close()
	target, err := root.Lstat("target")
	if os.IsNotExist(err) || (err == nil && !target.IsDir()) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("cannot inspect checkout Rust build cache")
	}
	if _, err := linkedWorkspace(wt); err != nil {
		return nil, nil
	}
	manifest, manifestErr := root.Lstat("Cargo.toml")
	if manifestErr != nil || !manifest.Mode().IsRegular() {
		return nil, nil
	}
	// Only remove an ignored cache with no tracked files. Untracked source
	// under a non-ignored target, or tracked content under any target, stays.
	ignore := helperCommand(ctx, "git", "--no-optional-locks", "check-ignore", "--quiet", "--", "target/")
	ignore.Dir = wt
	if err := ignore.Run(); err != nil {
		return nil, nil
	}
	list := helperCommand(ctx, "git", "--no-optional-locks", "ls-files", "-z", "--", "target")
	list.Dir = wt
	files, err := list.Output()
	if err != nil {
		return nil, errors.New("cannot check checkout Rust build cache for tracked files")
	}
	if len(files) != 0 {
		return nil, nil
	}
	label, _ := filepath.Rel(home, wt)
	return pruneBuildCache(ctx, root, "target", filepath.ToSlash(filepath.Join(label, "target")), dryRun)
}
