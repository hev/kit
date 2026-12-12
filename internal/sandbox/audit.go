package sandbox

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"path"
	"regexp"
	"strconv"
	"strings"
	"time"
)

var quotedCredential = regexp.MustCompile(`(?i)[a-z0-9_-]*(?:token|api[_-]?key|secret|password)[a-z0-9_-]*["']?\s*[:=]\s*["'][^"'\r\n]+["']`)
var bearerCredential = regexp.MustCompile(`(?i)\bBearer\s+[a-z0-9_./+-]{8,}`)

// A bundle contains history, not just the checkout. Audit every reachable
// object before a credential-free warm capture, including removed secrets.
// No rejection includes the offending value, path or Git diagnostic.
func auditRepo(ctx context.Context, dir, base string) error {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	list := exec.CommandContext(ctx, "git", "-C", dir, "rev-list", "--objects", base)
	var objects auditBuffer
	list.Stdout = &objects
	if list.Run() != nil {
		return errors.New("sandbox: cannot audit repository history (4 MiB object-list limit)")
	}
	var ids []string
	for _, line := range strings.Split(strings.TrimSpace(string(objects.data)), "\n") {
		id, name, _ := strings.Cut(line, " ")
		if len(id) != 40 && len(id) != 64 {
			return errors.New("sandbox: invalid repository object list")
		}
		if privateRepoPath(name) {
			return credentialHistoryError()
		}
		ids = append(ids, id)
		if len(ids) > 32768 {
			return errors.New("sandbox: repository history exceeds 32768-object audit limit")
		}
	}
	cmd := exec.CommandContext(ctx, "git", "-C", dir, "cat-file", "--batch")
	cmd.Stdin = strings.NewReader(strings.Join(ids, "\n") + "\n")
	pipe, e := cmd.StdoutPipe()
	if e != nil {
		return errors.New("sandbox: cannot audit repository objects")
	}
	if cmd.Start() != nil {
		return errors.New("sandbox: cannot audit repository objects")
	}
	finished := false
	defer func() {
		if !finished {
			cmd.Process.Kill()
			cmd.Wait()
		}
	}()
	reader := bufio.NewReaderSize(pipe, 128)
	var total int64
	for range ids {
		header, e := reader.ReadSlice('\n')
		fields := strings.Fields(string(header))
		if e != nil || len(fields) != 3 {
			return errors.New("sandbox: invalid repository object")
		}
		size, e := strconv.ParseInt(fields[2], 10, 64)
		total += size
		if e != nil || size < 0 || size > 5<<20 || total > 256<<20 {
			return errors.New("sandbox: repository exceeds bounded history audit limits")
		}
		data := make([]byte, int(size)+1)
		if _, e = io.ReadFull(reader, data); e != nil || data[len(data)-1] != '\n' {
			return errors.New("sandbox: incomplete repository object")
		}
		data = data[:len(data)-1]
		if token.Match(data) || credential.Match(data) || quotedCredential.Match(data) || bearerCredential.Match(data) || bytes.Contains(data, []byte("PRIVATE KEY-----")) {
			return credentialHistoryError()
		}
		// Tree entries can name a forbidden file even when the same blob was first
		// enumerated under another name by rev-list.
		if fields[1] == "tree" && privateTree(data) {
			return credentialHistoryError()
		}
		if ctx.Err() != nil {
			return errors.New("sandbox: repository audit deadline")
		}
	}
	e = cmd.Wait()
	finished = true
	if e != nil {
		return errors.New("sandbox: repository audit failed")
	}
	return nil
}
func credentialHistoryError() error {
	return errors.New("sandbox: repository history contains credentials or private configuration; warm capture refused")
}
func privateRepoPath(name string) bool {
	name = strings.Trim(name, "\"")
	for _, part := range strings.Split(name, "/") {
		switch part {
		case ".ssh", ".aws", ".gnupg", ".env", "id_rsa", "id_ed25519", "id_ecdsa", "credentials", "credentials.json", "credentials.toml", "auth.json", ".gitconfig", ".npmrc", ".pypirc", "kubeconfig":
			return true
		}
		if strings.HasPrefix(part, ".env.") {
			return true
		}
	}
	return strings.HasSuffix(name, ".hev/config.toml") || strings.HasSuffix(name, ".hev/daemon-status.json") || path.Base(name) == "ring.key"
}
func privateTree(data []byte) bool {
	for len(data) > 0 {
		space := bytes.IndexByte(data, ' ')
		if space < 0 {
			return true
		}
		data = data[space+1:]
		end := bytes.IndexByte(data, 0)
		if end < 0 || len(data) < end+21 {
			return true
		}
		if privateRepoPath(string(data[:end])) {
			return true
		}
		data = data[end+21:]
	}
	return false
}

type auditBuffer struct{ data []byte }

func (b *auditBuffer) Write(p []byte) (int, error) {
	if len(b.data)+len(p) > 4<<20 {
		return 0, errors.New("audit limit")
	}
	b.data = append(b.data, p...)
	return len(p), nil
}
