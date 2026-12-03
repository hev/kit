package cli

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/board/store"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/redact"
)

const (
	archiveVersion     = 1
	maxTransferArchive = 256 << 20
	maxTransferPosts   = 1000000
	// Preserve configured image limits up to the hosted client's response cap.
	maxTransferImage = 64 << 20
)

type archiveThread struct {
	Version int `json:"version"`
	store.ThreadSnapshot
}

type transferImages func(hash string, limit int64) ([]byte, error)

type transferArchive struct {
	threads    []archiveThread
	image      transferImages
	imageLimit int64
	size       int
	posts      int
}

var (
	transferSlug    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	archiveHomePath = regexp.MustCompile(`(?:/(?:home|Users|private/tmp|tmp)/|[A-Za-z]:[\\/](?:Users|Temp)[\\/])[^\s"'<>|)\]]+`)
)

func archiveText(s string) string {
	return archiveHomePath.ReplaceAllString(redact.HideKitKeys(s, ""), "[redacted-path]")
}

func cleanArchivePoster(p *store.Poster) {
	for _, field := range []*string{&p.Author, &p.Role, &p.Host, &p.Instance, &p.Session, &p.AuthorName} {
		*field = archiveText(*field)
	}
}

func (a *transferArchive) add(t archiveThread) error {
	if t.Version != archiveVersion {
		return errors.New("unsupported board archive version")
	}
	if len(a.threads) >= maxTransferThreads || len(t.Posts) > maxTransferPosts-a.posts {
		return errors.New("board exceeds the migration record limit")
	}
	if t.Thread.ID <= 0 || !transferSlug.MatchString(t.Thread.Board) || strings.TrimSpace(t.Thread.Title) == "" || len(t.Posts) == 0 {
		return errors.New("invalid thread metadata or missing opening post")
	}
	t.Thread.Last, t.Thread.Excerpt = nil, ""
	t.Thread.Title = archiveText(t.Thread.Title)
	cleanArchivePoster(&t.Thread.Poster)
	for i := range t.Thread.Tags {
		t.Thread.Tags[i] = archiveText(t.Thread.Tags[i])
	}
	slices.Sort(t.Thread.Tags)
	sort.Slice(t.Posts, func(i, j int) bool { return t.Posts[i].N < t.Posts[j].N })
	for i := range t.Posts {
		p := &t.Posts[i]
		if p.ThreadID != t.Thread.ID || p.N <= 0 || (i == 0 && p.N != 1) || (i > 0 && p.N == t.Posts[i-1].N) ||
			strings.TrimSpace(p.Body) == "" || len(p.Images) > store.MaxImages {
			return errors.New("invalid post, post number, or image count")
		}
		p.Body, p.Title, p.Board = archiveText(p.Body), "", ""
		cleanArchivePoster(&p.Poster)
		for j := range p.Images {
			im := &p.Images[j]
			if !blob.ValidHash(im.SHA256) || im.Size < 0 || im.Size > maxTransferImage {
				return errors.New("invalid image hash or size")
			}
			if im.Type != "" && !slices.Contains(blob.Accepted, im.Type) {
				return errors.New("unsupported image type in archive")
			}
			im.Path, im.URL, im.Name = "", "", archiveText(store.CleanName(im.Name))
		}
		// IDs in archives are generated from legacy numeric identifiers.
		p.ID = fmt.Sprintf("p:%d:%d", t.Thread.ID, p.N)
		if p.N == 1 {
			p.ID = fmt.Sprintf("t:%d", t.Thread.ID)
		}
	}
	raw, err := json.Marshal(t)
	if err != nil || len(raw) >= maxTransferResponse || len(raw) > maxTransferArchive-a.size {
		return errors.New("board exceeds the archive size limit")
	}
	a.size += len(raw)
	a.posts += len(t.Posts)
	a.threads = append(a.threads, t)
	return nil
}

func (a *transferArchive) order() error {
	sort.Slice(a.threads, func(i, j int) bool {
		l, r := a.threads[i].Thread, a.threads[j].Thread
		if l.Board != r.Board {
			return l.Board < r.Board
		}
		return l.ID < r.ID
	})
	for i := 1; i < len(a.threads); i++ {
		l, r := a.threads[i-1].Thread, a.threads[i].Thread
		if l.Board == r.Board && l.ID == r.ID {
			return errors.New("duplicate legacy thread in board archive")
		}
	}
	return nil
}

func readBoardArchive(in io.Reader, a *transferArchive) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 64<<10), maxTransferResponse)
	var size int
	for line := 1; scanner.Scan(); line++ {
		raw := scanner.Bytes()
		size += len(raw) + 1
		if size > maxTransferArchive {
			return errors.New("board archive exceeds the size limit")
		}
		var t archiveThread
		if json.Unmarshal(raw, &t) != nil {
			return fmt.Errorf("malformed board archive at line %d", line)
		}
		if err := a.add(t); err != nil {
			return fmt.Errorf("board archive line %d: %w", line, err)
		}
	}
	if scanner.Err() != nil {
		return errors.New("could not read board archive, or a record exceeds the size limit")
	}
	return a.order()
}

func readTransferImage(path string, limit int64) ([]byte, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.New("image bytes are missing or unreadable")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("image must be a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("image bytes are missing or unreadable")
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, errors.New("could not read image bytes")
	}
	return data, nil
}

func (a *transferArchive) imageBytes(im store.Image, limit int64) ([]byte, error) {
	limit = min(a.imageLimit, limit)
	if im.Size > limit {
		return nil, errors.New("image exceeds the board size limit")
	}
	data, err := a.image(im.SHA256, limit)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("image exceeds the board size limit")
	}
	m, err := blob.Inspect(data)
	if err != nil || m.SHA256 != im.SHA256 || (im.Size != 0 && im.Size != int64(len(data))) {
		return nil, errors.New("image format, hash, or size does not match the archive")
	}
	return data, nil
}

func archiveImageLimit(api transferHTTP) (int64, error) {
	var lim struct {
		MaxBytes int64 `json:"max_bytes"`
	}
	err := api.getJSON("/api/blobs", &lim)
	if transferStatus(err, 404) || transferStatus(err, 405) {
		return blob.DefaultMaxBytes, nil
	}
	if err != nil {
		return 0, err
	}
	if lim.MaxBytes <= 0 {
		return 0, errors.New("board returned an invalid image size limit")
	}
	return min(lim.MaxBytes, maxTransferImage), nil
}

func (a *transferArchive) fromHTTP(api transferHTTP, images bool) error {
	threads, err := api.threads("")
	if err != nil {
		return err
	}
	for _, row := range threads {
		t, err := api.thread(row.ID)
		if err != nil {
			return fmt.Errorf("read legacy thread #%d: %w", row.ID, err)
		}
		if len(t.Posts)-1 < t.Thread.Replies {
			return fmt.Errorf("legacy thread #%d returned fewer posts than expected", row.ID)
		}
		if err := a.add(archiveThread{Version: archiveVersion, ThreadSnapshot: t}); err != nil {
			return fmt.Errorf("legacy thread #%d: %w", row.ID, err)
		}
	}
	if images && a.hasImages() {
		a.imageLimit, err = archiveImageLimit(api)
		if err != nil {
			return fmt.Errorf("read source image limit: %w", err)
		}
	}
	a.image = func(hash string, limit int64) ([]byte, error) {
		return api.get(store.ImagePath(hash), limit)
	}
	return a.order()
}

func (a *transferArchive) hasImages() bool {
	for _, t := range a.threads {
		for _, p := range t.Posts {
			if len(p.Images) != 0 {
				return true
			}
		}
	}
	return false
}

func (a *transferArchive) fromDir(dir string) error {
	var validation error
	err := store.WalkFiles(dir, func(t store.ThreadSnapshot) error {
		validation = a.add(archiveThread{Version: archiveVersion, ThreadSnapshot: t})
		return validation
	})
	if validation != nil {
		return validation
	}
	if err != nil {
		return errors.New("could not read filesystem board; check the source directory and post files")
	}
	b := blob.New(filepath.Join(dir, "blobs"), 0)
	a.imageLimit = maxTransferImage
	a.image = func(hash string, limit int64) ([]byte, error) {
		return readTransferImage(b.Path(hash), limit)
	}
	return a.order()
}

func (a *transferArchive) exportImages(dir string) error {
	if err := platformops.MkdirAll(dir, 0o700); err != nil {
		return errors.New("could not create archive images directory")
	}
	written := make(map[string]bool)
	for _, t := range a.threads {
		for _, p := range t.Posts {
			for _, im := range p.Images {
				if written[im.SHA256] {
					continue
				}
				data, err := a.imageBytes(im, maxTransferImage)
				if err != nil {
					return fmt.Errorf("legacy thread #%d post #%d image: %w", t.Thread.ID, p.N, err)
				}
				if platformops.WriteFileAtomic(filepath.Join(dir, im.SHA256), data, 0o600) != nil {
					return errors.New("could not write archive image")
				}
				written[im.SHA256] = true
			}
		}
	}
	return nil
}

func (a *transferArchive) write(out io.Writer) error {
	enc := json.NewEncoder(out)
	for _, t := range a.threads {
		if err := enc.Encode(t); err != nil {
			return errors.New("could not write board archive")
		}
	}
	return nil
}
