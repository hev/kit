package dispatch

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Imported commits are untrusted VM output. Inspect them in a private bare
// repository before any checkout; never run repository hooks or filters here.
func importSandboxResult(ctx context.Context, wt, bundle, branch string, secrets ...string) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	data, e := os.ReadFile(bundle)
	if e != nil || len(data) > 48<<20 || !bytes.HasPrefix(data, []byte("# v2 git bundle\n")) {
		return errors.New("sandbox: invalid result bundle")
	}
	end := bytes.Index(data, []byte("\n\n"))
	if end < 0 || end > 64<<10 || len(data) < end+14 {
		return errors.New("sandbox: invalid result bundle header")
	}
	for _, line := range strings.Split(string(data[:end]), "\n")[1:] {
		if strings.HasPrefix(line, "-") {
			return errors.New("sandbox: incomplete result bundle")
		}
	}
	pack := data[end+2:]
	if !bytes.HasPrefix(pack, []byte("PACK")) || binary.BigEndian.Uint32(pack[4:8]) != 2 || binary.BigEndian.Uint32(pack[8:12]) > 32768 {
		return errors.New("sandbox: result object count exceeds limit")
	}
	stage, e := os.MkdirTemp(filepath.Dir(bundle), ".sandbox-import-")
	if e != nil {
		return errors.New("sandbox: cannot stage result validation")
	}
	defer os.RemoveAll(stage)
	bare := filepath.Join(stage, "objects.git")
	cleanEnv := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + stage, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull, "GIT_CONFIG_SYSTEM=" + os.DevNull, "GIT_TERMINAL_PROMPT=0", "GIT_ATTR_NOSYSTEM=1"}
	safe := []string{"-c", "core.hooksPath=" + os.DevNull, "-c", "core.fsmonitor=false", "-c", "core.attributesFile=" + os.DevNull, "-c", "submodule.recurse=false", "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "fetch.fsckObjects=true", "-c", "core.bigFileThreshold=5m", "-c", "pack.windowMemory=16m", "-c", "pack.deltaCacheSize=16m", "-c", "pack.threads=1"}
	run := func(dir string, opts, args []string, env []string) error {
		argv := append([]string{"-C", dir}, opts...)
		argv = append(argv, args...)
		c := sandboxGitCommand(ctx, argv...)
		c.Env = env
		cleanup, e := startSourceChild(c, "")
		if e != nil {
			return e
		}
		defer cleanup()
		return c.Wait()
	}
	if run(stage, safe, []string{"init", "--bare", "--template=", bare}, cleanEnv) != nil || run(bare, safe, []string{"fetch", bundle, "refs/heads/" + branch + ":refs/heads/result"}, cleanEnv) != nil {
		return errors.New("sandbox: cannot validate result history")
	}
	c := sandboxGitCommand(ctx, "-C", bare, "cat-file", "--batch-check=%(objectname) %(objectsize)", "--batch-all-objects")
	c.Env = cleanEnv
	sizes, e := sandboxGitOutput(c, 1<<20)
	if e != nil {
		return errors.New("sandbox: cannot inspect result sizes")
	}
	var total int64
	var objectIDs []string
	for _, line := range strings.Split(strings.TrimSpace(string(sizes)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return errors.New("sandbox: invalid result metadata")
		}
		n, e := strconv.ParseInt(fields[1], 10, 64)
		if e != nil || n < 0 || n > 5<<20 {
			return errors.New("sandbox: result object exceeds 5 MiB limit")
		}
		total += n
		if total > 256<<20 {
			return errors.New("sandbox: expanded result history exceeds 256 MiB limit")
		}
		objectIDs = append(objectIDs, fields[0])
	}
	if len(secrets) > 0 {
		if err := checkSandboxResultSecrets(ctx, bare, cleanEnv, objectIDs, secrets); err != nil {
			return err
		}
	}

	// Count materialized paths as well as unique objects: one blob may be
	// referenced by thousands of filenames in the checkout.
	treeCmd := sandboxGitCommand(ctx, "-C", bare, "ls-tree", "-rlz", "refs/heads/result")
	treeCmd.Env = cleanEnv
	treeData, e := sandboxGitOutput(treeCmd, 4<<20)
	if e != nil {
		return errors.New("sandbox: result tree metadata exceeds limit")
	}
	var checkoutBytes int64
	entries := 0
	for _, entry := range bytes.Split(treeData, []byte{0}) {
		if len(entry) == 0 {
			continue
		}
		entries++
		if entries > 16384 {
			return errors.New("sandbox: result checkout exceeds path limit")
		}
		tab := bytes.IndexByte(entry, '\t')
		if tab < 0 {
			return errors.New("sandbox: invalid result tree")
		}
		fields := strings.Fields(string(entry[:tab]))
		if len(fields) != 4 {
			return errors.New("sandbox: invalid result tree")
		}
		if fields[1] == "commit" {
			continue
		}
		size, err := strconv.ParseInt(fields[3], 10, 64)
		if err != nil || size < 0 {
			return errors.New("sandbox: invalid result tree size")
		}
		checkoutBytes += size
		if checkoutBytes > 256<<20 {
			return errors.New("sandbox: result checkout exceeds 256 MiB limit")
		}
	}
	// Clear every configured filter, not merely names in the incoming attributes.
	// Otherwise a committed .gitattributes could execute a host filter on checkout.
	config := sandboxGitCommand(ctx, "-C", wt, "config", "--name-only", "--get-regexp", `^filter\..*\.(process|smudge|clean|required)$`)
	keys, e := sandboxGitOutput(config, 64<<10)
	if e != nil {
		var exit *exec.ExitError
		if !errors.As(e, &exit) || exit.ExitCode() != 1 {
			return errors.New("sandbox: cannot inspect host filters")
		}
	}
	hostOpts := append([]string(nil), safe...)
	seen := map[string]bool{}
	for _, key := range strings.Split(strings.TrimSpace(string(keys)), "\n") {
		if key == "" {
			continue
		}
		if len(key) > 256 || len(seen) >= 256 {
			return errors.New("sandbox: host filter configuration exceeds limit")
		}
		last := strings.LastIndexByte(key, '.')
		if last < 0 {
			return errors.New("sandbox: invalid host filter configuration")
		}
		prefix := key[:last]
		if seen[prefix] {
			continue
		}
		seen[prefix] = true
		for _, name := range []string{"process", "smudge", "clean"} {
			hostOpts = append(hostOpts, "-c", prefix+"."+name+"=")
		}
		hostOpts = append(hostOpts, "-c", prefix+".required=false")
	}
	if run(wt, hostOpts, []string{"fetch", bare, "refs/heads/result"}, nil) != nil {
		return errors.New("sandbox: cannot import worker commits")
	}
	if run(wt, hostOpts, []string{"merge", "--ff-only", "FETCH_HEAD"}, nil) != nil {
		return errors.New("sandbox: worker history is not a fast forward")
	}
	return nil
}
func sandboxGitOutput(c *exec.Cmd, limit int64) ([]byte, error) {
	pipe, e := c.StdoutPipe()
	if e != nil {
		return nil, e
	}
	cleanup, e := startSourceChild(c, "")
	if e != nil {
		return nil, e
	}
	defer cleanup()
	data, readErr := io.ReadAll(io.LimitReader(pipe, limit+1))
	if int64(len(data)) > limit {
		c.Process.Kill()
		c.Wait()
		return nil, errors.New("sandbox: Git metadata limit")
	}
	e = c.Wait()
	if readErr != nil {
		return nil, readErr
	}
	return data, e
}

func checkSandboxResultSecrets(ctx context.Context, bare string, env, ids, secrets []string) error {
	c := sandboxGitCommand(ctx, "-C", bare, "cat-file", "--batch")
	c.Env = env
	c.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	pipe, e := c.StdoutPipe()
	if e != nil {
		return errors.New("sandbox: cannot inspect result credentials")
	}
	cleanup, e := startSourceChild(c, "")
	if e != nil {
		return errors.New("sandbox: cannot inspect result credentials")
	}
	defer func() { cleanup(); c.Wait() }()
	reader := bufio.NewReaderSize(pipe, 128)
	for range ids {
		header, e := reader.ReadSlice('\n')
		fields := strings.Fields(string(header))
		if e != nil || len(fields) != 3 {
			return errors.New("sandbox: invalid result object")
		}
		size, e := strconv.ParseInt(fields[2], 10, 64)
		if e != nil || size < 0 || size > 5<<20 {
			return errors.New("sandbox: result object exceeds limit")
		}
		data := make([]byte, int(size)+1)
		if _, e = io.ReadFull(reader, data); e != nil {
			return errors.New("sandbox: incomplete result object")
		}
		for _, secret := range secrets {
			if secret != "" && bytes.Contains(data, []byte(secret)) {
				c.Process.Kill()
				return errors.New("sandbox: result contains runtime credentials")
			}
		}
	}
	if e = c.Wait(); e != nil {
		return errors.New("sandbox: cannot verify result credentials")
	}
	return nil
}

func sandboxGitCommand(ctx context.Context, args ...string) *exec.Cmd {
	if runtime.GOOS == "linux" {
		// Bound decompression before Git can inspect object metadata. A tiny delta
		// may advertise an enormous result, so compressed byte limits alone are
		// insufficient. The limit applies only to this owned child process tree.
		bounded := []string{"--as=536870912", "--cpu=20", "--fsize=536870912", "--nofile=256", "--", "git"}
		bounded = append(bounded, args...)
		return exec.CommandContext(ctx, "prlimit", bounded...)
	}
	return exec.CommandContext(ctx, "git", args...)
}
