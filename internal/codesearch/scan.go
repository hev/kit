// Package codesearch publishes derived, explicitly eligible Git snapshots.
package codesearch

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	MaxFileBytes     = 256 << 10
	MaxSnapshotBytes = 16 << 20
	MaxFiles         = 4096
	maxCandidates    = 4 * MaxFiles
)

var ErrScan = errors.New("code snapshot unavailable or incomplete")

type File struct {
	Path    string `json:"path"`
	SHA256  string `json:"content_hash"`
	Content string `json:"content"`
	Dirty   bool   `json:"dirty"`
}

type candidate struct {
	path, oid string
	dirty     bool
	info      os.FileInfo
}

func records(data []byte) ([]string, error) {
	if len(data) == 0 {
		return nil, nil
	}
	if data[len(data)-1] != 0 || bytes.Count(data, []byte{0}) > maxCandidates {
		return nil, ErrScan
	}
	return strings.Split(string(data[:len(data)-1]), "\x00"), nil
}

// Only index entries and explicitly named untracked files can enter the
// inventory. Never follow a symlink or descend into a submodule.
func inventory(ctx context.Context, root string, dir *os.Root, untracked []string) ([]candidate, error) {
	index, err := git(ctx, root, "ls-files", "--cached", "--stage", "-z")
	if err != nil {
		return nil, err
	}
	rows, err := records(index)
	if err != nil {
		return nil, err
	}
	staged, err := git(ctx, root, "diff", "--cached", "--no-renames", "--no-ext-diff", "--no-textconv", "--name-only", "-z", "HEAD", "--")
	if err != nil {
		return nil, err
	}
	changed, err := records(staged)
	if err != nil {
		return nil, err
	}
	dirty := make(map[string]bool, len(changed))
	for _, p := range changed {
		dirty[p] = true
	}
	var files []candidate
	for _, row := range rows {
		meta, p, ok := strings.Cut(row, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 || fields[2] != "0" || !objectID(fields[1]) {
			// Unmerged index stages do not represent a complete worktree.
			return nil, ErrScan
		}
		if fields[0] == "100644" || fields[0] == "100755" {
			files = append(files, candidate{path: p, oid: fields[1], dirty: dirty[p]})
		}
	}
	if len(untracked) > 0 {
		if len(untracked) > MaxFiles {
			return nil, ErrScan
		}
		eligible := make(map[string]bool, len(untracked))
		for _, p := range untracked {
			eligible[p] = true
		}
		data, err := git(ctx, root, "ls-files", "-z", "--others", "--exclude-standard")
		if err != nil {
			return nil, err
		}
		other, err := records(data)
		if err != nil {
			return nil, err
		}
		for _, p := range other {
			if eligible[p] {
				files = append(files, candidate{path: p, dirty: true})
			}
		}
	}

	var paths bytes.Buffer
	regular := files[:0]
	for _, item := range files {
		if ctx.Err() != nil {
			return nil, ErrScan
		}
		if !safePath(item.path) {
			continue
		}
		st, err := regularFile(dir, item.path)
		if err != nil {
			return nil, err
		}
		if st == nil || st.Size() > MaxFileBytes {
			continue
		}
		item.info = st
		regular = append(regular, item)
		paths.WriteString(item.path)
		paths.WriteByte(0)
	}
	// --no-index applies ignore rules even to force-added or formerly tracked files.
	raw, err := gitInput(ctx, root, paths.Bytes(), true, "check-ignore", "--no-index", "-z", "--stdin")
	if err != nil {
		return nil, err
	}
	excluded, err := records(raw)
	if err != nil {
		return nil, err
	}
	ignored := make(map[string]bool, len(excluded))
	for _, p := range excluded {
		ignored[p] = true
	}
	kept := regular[:0]
	for _, item := range regular {
		if !ignored[item.path] {
			kept = append(kept, item)
		}
	}
	if len(kept) > MaxFiles {
		return nil, ErrScan
	}
	return kept, nil
}

func regularFile(root *os.Root, p string) (os.FileInfo, error) {
	parts := strings.Split(p, "/")
	for i := range parts {
		st, err := root.Lstat(filepath.FromSlash(strings.Join(parts[:i+1], "/")))
		if os.IsNotExist(err) {
			return nil, nil // deleted in the working tree
		}
		if err != nil {
			return nil, ErrScan
		}
		if i == len(parts)-1 {
			if st.Mode().IsRegular() {
				return st, nil
			}
		} else if !st.IsDir() {
			return nil, nil
		}
	}
	return nil, nil
}

func sameFile(a, b os.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.Mode() == b.Mode() && a.ModTime().Equal(b.ModTime())
}

// A hard link can alias a file outside the checkout, even under os.Root.
// An unreadable or changing link count invalidates the scan. Only confirmed
// ineligible entries may be omitted from a complete replacement.
func readCandidate(dir *os.Root, item candidate) ([]byte, bool, error) {
	f, err := dir.OpenFile(filepath.FromSlash(item.path), readFlags, 0)
	if err != nil {
		return nil, false, ErrScan
	}
	defer f.Close()
	check := func() (bool, error) {
		info, err := f.Stat()
		if err != nil || !sameFile(item.info, info) {
			return false, ErrScan
		}
		return singleLink(f, info)
	}
	if ok, err := check(); err != nil || !ok {
		return nil, false, err
	}
	b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil || int64(len(b)) != item.info.Size() {
		return nil, false, ErrScan
	}
	if ok, err := check(); err != nil || !ok {
		return nil, false, ErrScan
	}
	return b, true, nil
}

// Compare raw worktree bytes to the index without running checkout filters
// or external diff drivers. This also catches assume-unchanged edits.
func matchesBlob(oid string, b []byte) bool {
	var h hash.Hash
	switch len(oid) {
	case 40:
		h = sha1.New() // Git object identity only. The wire always uses SHA-256.
	case 64:
		h = sha256.New()
	default:
		return false
	}
	fmt.Fprintf(h, "blob %d\x00", len(b))
	h.Write(b)
	return hex.EncodeToString(h.Sum(nil)) == oid
}

// Scan returns all eligible bytes, or nothing if the inventory changed during
// the read. A partial scan must never be mistaken for a set of deletions.
func Scan(ctx context.Context, root string, untracked []string) ([]File, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, ErrScan
	}
	defer dir.Close()
	items, err := inventory(ctx, root, dir, untracked)
	if err != nil {
		return nil, err
	}
	result := []File{}
	total := 0
	for _, item := range items {
		if ctx.Err() != nil {
			return nil, ErrScan
		}
		b, eligible, err := readCandidate(dir, item)
		if err != nil {
			return nil, err
		}
		if !eligible {
			continue
		}
		total += len(b)
		if total > MaxSnapshotBytes {
			return nil, ErrScan
		}
		if !textFile(b) || sensitive(string(b)) {
			continue
		}
		result = append(result, File{
			Path: item.path, SHA256: digest(b), Content: string(b),
			Dirty: item.dirty || !matchesBlob(item.oid, b),
		})
	}
	final, err := inventory(ctx, root, dir, untracked)
	if err != nil || len(final) != len(items) {
		return nil, ErrScan
	}
	for i, a := range items {
		b := final[i]
		if a.path != b.path || a.oid != b.oid || a.dirty != b.dirty || !sameFile(a.info, b.info) {
			return nil, ErrScan
		}
	}
	return result, nil
}

func textFile(b []byte) bool {
	if !utf8.Valid(b) {
		return false
	}
	for _, c := range b {
		if c < 32 && c != '\n' && c != '\r' && c != '\t' && c != '\f' {
			return false
		}
	}
	return true
}
