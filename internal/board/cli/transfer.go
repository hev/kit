package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/board/settings"
	"github.com/hev/kit/internal/platformops"
	"github.com/hev/kit/internal/workspace"
)

func parseTransferFlags(fs *flag.FlagSet, args []string) error {
	fs.SetOutput(io.Discard)
	err := fs.Parse(args)
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	if err != nil || fs.NArg() != 0 {
		return errors.New("invalid board transfer flags; see hev board --help")
	}
	missing := false
	fs.Visit(func(f *flag.Flag) {
		value, ok := f.Value.(flag.Getter).Get().(string)
		if ok && f.Name != "tag-prefix" && (value == "" || strings.HasPrefix(value, "--")) {
			missing = true
		}
	})
	if missing {
		return errors.New("board transfer option needs a value; see hev board --help")
	}
	return nil
}

func runExport(args []string, w workspace.Selection) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	fromURL := fs.String("from-url", "", "")
	fromDir := fs.String("from-dir", "", "")
	out := fs.String("out", "-", "")
	images := fs.String("images-dir", "", "")
	if err := parseTransferFlags(fs, args); err != nil {
		return err
	}
	a, err := loadTransferSource(w, *fromURL, *fromDir, "", *images, *images != "", true)
	if err != nil {
		return err
	}
	if *images != "" {
		if err := a.exportImages(*images); err != nil {
			return err
		}
	}
	if *out == "-" {
		return a.write(os.Stdout)
	}
	return writeTransferArchive(a, *out)
}

func writeTransferArchive(a *transferArchive, path string) error {
	f, err := platformops.CreateTemp(filepath.Dir(path), ".board-export-*")
	if err != nil {
		return errors.New("could not open archive output")
	}
	defer os.Remove(f.Name())
	writeErr := a.write(f)
	syncErr := f.Sync()
	closeErr := f.Close()
	if writeErr != nil || syncErr != nil || closeErr != nil || platformops.Rename(f.Name(), path) != nil {
		return errors.New("could not save board archive")
	}
	return nil
}

func loadTransferSource(w workspace.Selection, fromURL, fromDir, fromFile, images string, wantImages, exporting bool) (*transferArchive, error) {
	count := 0
	for _, path := range []string{fromURL, fromDir, fromFile} {
		if path != "" {
			count++
		}
	}
	if count > 1 || (!exporting && count == 0) {
		return nil, errors.New("choose one board migration source; see hev board --help")
	}
	if !exporting && images != "" && fromFile == "" {
		return nil, errors.New("--images-dir on import requires --from-file")
	}
	a := &transferArchive{}
	switch {
	case fromDir != "":
		return a, a.fromDir(fromDir)
	case fromFile != "":
		in := os.Stdin
		if fromFile != "-" {
			f, err := os.Open(fromFile)
			if err != nil {
				return nil, errors.New("could not open board archive")
			}
			in = f
			defer in.Close()
		}
		if images == "" && fromFile != "-" {
			images = fromFile + ".images"
		}
		a.imageLimit = maxTransferImage
		a.image = func(hash string, limit int64) ([]byte, error) {
			if images == "" {
				return nil, errors.New("supply --images-dir for images in a stdin archive")
			}
			return readTransferImage(filepath.Join(images, hash), limit)
		}
		return a, readBoardArchive(in, a)
	case fromURL != "":
		api, err := newTransferHTTP(fromURL, false)
		if err != nil {
			return nil, err
		}
		return a, a.fromHTTP(api, wantImages)
	default:
		dir, err := connectTransferWorkspace(w)
		if err != nil {
			return nil, err
		}
		if dir != "" {
			return a, a.fromDir(dir)
		}
		api, err := newTransferHTTP(baseURL(), true)
		if err != nil {
			return nil, err
		}
		return a, a.fromHTTP(api, wantImages)
	}
}

// Discover the active file path without opening it. The existing workspace
// resolution still opens the in-process Layer handler where appropriate.
func connectTransferWorkspace(w workspace.Selection) (string, error) {
	dir := ""
	if err := connectWorkspaceWithFiles(w, func(path string) error {
		dir = path
		return nil
	}); err != nil {
		return "", errors.New("could not open the active board")
	}
	return dir, nil
}

func runImport(args []string, w workspace.Selection) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	fromURL := fs.String("from-url", "", "")
	fromFile := fs.String("from-file", "", "")
	fromDir := fs.String("from-dir", "", "")
	images := fs.String("images-dir", "", "")
	state := fs.String("state", "", "")
	dry := fs.Bool("dry-run", false, "")
	prefix := fs.String("tag-prefix", "", "")
	if err := parseTransferFlags(fs, args); err != nil {
		return err
	}
	if len(*prefix) > 128 || strings.ContainsFunc(*prefix, unicode.IsControl) {
		return errors.New("tag prefix is too long or contains a control character")
	}
	tagPrefix := strings.ToLower(archiveText(strings.TrimSpace(*prefix)))
	a, err := loadTransferSource(w, *fromURL, *fromDir, *fromFile, *images, true, false)
	if err != nil {
		return err
	}
	localPath, err := connectTransferWorkspace(w)
	if err != nil {
		return err
	}
	m := migrationTarget{dryRun: *dry, tagPrefix: tagPrefix, uploaded: make(map[string]bool)}
	if localPath != "" {
		targetAbs, err := filepath.Abs(localPath)
		if err != nil {
			return errors.New("could not resolve active board directory")
		}
		if *fromDir != "" && sameBoardDirectory(*fromDir, targetAbs) {
			return errors.New("source and target are the same filesystem board")
		}
		localPath = targetAbs
	}
	if m.api, err = newTransferHTTP(baseURL(), true); err != nil {
		return err
	}
	if *fromURL != "" && localPath == "" && m.api.kit == nil {
		src, _ := newTransferHTTP(*fromURL, false)
		if src.base == m.api.base {
			return errors.New("source and target are the same HTTP board")
		}
	}
	targetID := m.api.base
	if m.api.kit != nil {
		targetID = "hosted:" + targetID
	} else if localPath != "" {
		targetID = "files:" + localPath
	} else if w.IsolatedStorage() && !settings.Current.URLSet {
		targetID = "layer:" + localDir
	}
	target := transferDigest(targetID)
	m.statePath = *state
	if m.statePath == "" {
		m.statePath = filepath.Join(settings.Dir(), "imports", target+".json")
	}
	if !m.dryRun {
		unlock, err := checkpointLock(m.statePath)
		if err != nil {
			return err
		}
		defer unlock()
	}
	m.state, err = loadTransferCheckpoint(m.statePath, target)
	if err != nil {
		return err
	}
	if localPath != "" {
		if m.dryRun {
			var localArchive transferArchive
			if _, err := os.Stat(filepath.Join(localPath, "threads")); !errors.Is(err, os.ErrNotExist) {
				if err := localArchive.fromDir(localPath); err != nil {
					return err
				}
			}
			m.files = append([]archiveThread{}, localArchive.threads...)
			m.limit = settings.Current.MaxImageBytes
			if m.limit <= 0 {
				m.limit = blob.DefaultMaxBytes
			}
		} else if err := connectFiles(localPath); err != nil {
			return errors.New("could not open the active filesystem board")
		}
	}
	for _, t := range a.threads {
		if err := m.importThread(a, t); err != nil {
			return fmt.Errorf("legacy thread #%d: %w", t.Thread.ID, err)
		}
	}
	if m.dryRun {
		fmt.Printf("Dry run: threads to create %d, replies to append %d, images to upload %d, posts already imported %d\n",
			m.summary.Threads, m.summary.Replies, m.summary.Images, m.summary.Skipped)
	} else {
		fmt.Printf("Imported %d threads, %d replies, %d images; %d posts already imported\n",
			m.summary.Threads, m.summary.Replies, m.summary.Images, m.summary.Skipped)
	}
	return nil
}

func sameBoardDirectory(a, b string) bool {
	left, err := filepath.Abs(a)
	if err == nil && left == b {
		return true
	}
	src, aErr := os.Stat(a)
	dst, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && os.SameFile(src, dst)
}
