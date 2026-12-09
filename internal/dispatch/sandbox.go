package dispatch

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"time"

	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/sandbox"
	"github.com/hev/kit/internal/secrets"
)

type sandboxReceipt struct {
	ID        string `json:"id"`
	RestoreMS int64  `json:"restore_ms"`
}

func awaitSandboxReceipt(dir string) (sandboxReceipt, error) {
	end := time.Now().Add(45 * time.Second)
	for time.Now().Before(end) {
		var receipt sandboxReceipt
		if readJSON(filepath.Join(dir, "sandbox.json"), &receipt) == nil && strings.HasPrefix(receipt.ID, "sbx-") {
			return receipt, nil
		}
		var r Result
		if readJSON(filepath.Join(dir, "result.json"), &r) == nil && !r.End.IsZero() {
			return receipt, errors.New("sandbox: worker ended before activation")
		}
		time.Sleep(20 * time.Millisecond)
	}
	return sandboxReceipt{}, errors.New("sandbox: activation receipt deadline; inspect run status")
}

// sandboxEnvironment is deliberately an allowlist: the host's HOME, SSH agent,
// daemon configuration and ambient cloud credentials must never cross the VM.
func sandboxEnvironment(env []string) map[string]string {
	allowed := map[string]bool{"OPENAI_API_KEY": true, "ANTHROPIC_API_KEY": true, "GH_TOKEN": true, "GITHUB_TOKEN": true, "XAI_API_KEY": true}
	out := map[string]string{}
	for _, kv := range env {
		k, v, ok := strings.Cut(kv, "=")
		if ok && allowed[k] {
			out[k] = v
		}
	}
	return out
}
func sandboxWorker(dir, wt, resultPath string, m Meta, r *Result, log io.Writer, signals <-chan os.Signal) (workerErr error) {
	if m.ContextBundle != nil || m.ContextDigest != "" || m.Parent != "" || m.Every != "" || len(m.ShelfSkills) > 0 || m.Namespace != "" || len(m.HarnessWrapper) > 0 {
		return errors.New("sandbox: context recipes, validators, schedules, host skills, namespaces and wrappers are not supported")
	}
	if runtime.GOOS == "linux" {
		if _, e := exec.LookPath("prlimit"); e != nil {
			return errors.New("sandbox: prlimit is required for bounded result import")
		}
	}
	var redactionValues []string
	defer func() {
		if workerErr != nil {
			workerErr = errors.New(sandbox.Redact(workerErr.Error(), redactionValues...))
			r.ExitCode = 1
		}
	}()
	recipe, e := sandbox.LoadRecipe(wt)
	if e != nil {
		return e
	}
	timeout := min(30*time.Minute, workerRemaining(m, r.Start))
	if timeout < time.Second {
		return errors.New("sandbox: run deadline exceeded")
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	go func() {
		select {
		case <-ctx.Done():
		case <-signals:
			cancel()
		}
	}()
	// Stop requests also work when the supervisor receives no signal.
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if exists(filepath.Join(dir, "stop")) {
					cancel()
					return
				}
			}
		}
	}()
	repo, e := sandboxRepo(wt, m.Repo)
	if e != nil {
		return e
	}
	v, lat, e := sandbox.DefaultStore().Restore(ctx, repo, m.Base, "default", recipe)
	if e != nil {
		return e
	}
	idleCtx, stopIdle := context.WithCancel(ctx)
	idleDone := make(chan struct{})
	defer func() { stopIdle(); <-idleDone }()
	activity := make(chan struct{}, 1)
	touch := func() {
		select {
		case activity <- struct{}{}:
		default:
		}
	}
	var idleExpired atomic.Bool
	go func() {
		defer close(idleDone)
		watchSandboxIdle(idleCtx, recipe.Timeout(), activity, func() { idleExpired.Store(true); cancel() })
	}()
	defer func() {
		if closeErr := v.Close(); closeErr != nil {
			workerErr = closeErr
			r.ExitCode = 1
		}
	}()
	if e = WriteJSON(filepath.Join(dir, "sandbox.json"), sandboxReceipt{ID: v.ID, RestoreMS: lat.Milliseconds()}); e != nil {
		return e
	}
	// Send the admitted revision each time: warm snapshot caches never replace
	// the order's actual source revision. No .git/config or host HOME is copied.
	head, e := command(wt, "git", "rev-parse", "HEAD")
	if e != nil {
		return e
	}
	bundle, e := sandbox.Bundle(ctx, wt, head)
	if e != nil {
		return e
	}
	if e = v.Checkout(ctx, bundle, head); e != nil {
		return e
	}
	descriptor, ok := harness.DispatchFor(m.Harness)
	if !ok {
		return errors.New("sandbox: unsupported harness")
	}
	prompt := fmt.Sprintf("Read ../order.md. Work in /run/repo. Write ../status.md and ../report.md. Commit changes on branch %s. The host returns your commits after teardown. %s", m.Branch, requestedPrompt("", m))
	args := runArgs(m, prompt)
	input, e := contextInput(dir, m)
	if e != nil {
		return e
	}
	var data []byte
	if input != nil {
		defer input.Close()
		data, e = io.ReadAll(io.LimitReader(input, 8<<20))
		if e != nil {
			return e
		}
	}
	order, e := os.ReadFile(filepath.Join(dir, "order.md"))
	if e != nil {
		return e
	}
	// Setup files are supplied on stdin to a bounded shell, never host mounts.
	setup := "mkdir -p /run/home; git config --global user.name 'Sandbox worker'; git config --global user.email 'sandbox@hev.invalid'; git checkout -B \"$1\"; printf '%s' \"$2\" > /run/order.md; shift 2; exec \"$@\""
	env, e := launchEnvironment(dir)
	if e != nil {
		return e
	}
	env, args, values, e := workspaceHarnessLaunch(m.WorkspaceName, ctx, m.ConfigPath, m.Harness, secrets.DefaultCaller("hev dispatch "+m.Name), env, args)
	if e != nil {
		return e
	}
	redactionValues = values
	scoped := sandboxEnvironment(env)
	var credentialValues []string
	for _, v := range scoped {
		values = append(values, v)
		credentialValues = append(credentialValues, v)
		redactionValues = append(redactionValues, v)
	}
	output := &sandbox.Output{Writer: log, Values: values}
	defer output.Flush()
	argv := []string{"sh", "-c", setup, "sandbox", m.Branch, string(order), descriptor.Binary}
	argv = append(argv, args...)
	result, e := v.Run(ctx, sandbox.RunRequest{Argv: argv, Env: scoped, Input: string(data), OnFiles: func(files map[string]string) {
		touch()
		for name, text := range files {
			if name == "status.md" || name == "report.md" {
				os.WriteFile(filepath.Join(dir, name), []byte(sandbox.Redact(text, values...)), 0600)
			}
		}
	}, Timeout: int(math.Ceil(timeout.Seconds()))}, func(b []byte) { touch(); output.Write(b) })
	stopIdle()
	<-idleDone
	if e == nil && ctx.Err() != nil {
		e = ctx.Err()
	}
	if e != nil {
		r.Timeout = sandboxTimedOut(ctx, e, idleExpired.Load())
		r.Stopped = !r.Timeout && ctx.Err() != nil
		return e
	}
	if e := v.Close(); e != nil {
		return e
	}
	for name, b := range result.Files {
		if name != "status.md" && name != "report.md" && name != "review-notes.json" {
			continue
		}
		if e = os.WriteFile(filepath.Join(dir, name), []byte(sandbox.Redact(b, values...)), 0600); e != nil {
			return e
		}
	}
	if result.Bundle == "" {
		return errors.New("sandbox: worker did not return a bounded commit bundle")
	}
	if result.Bundle != "" {
		b, e := base64.StdEncoding.DecodeString(result.Bundle)
		if e != nil || len(b) > 48<<20 {
			return errors.New("sandbox: invalid result bundle")
		}
		path := filepath.Join(dir, "sandbox-result.bundle")
		defer os.Remove(path)
		if e = os.WriteFile(path, b, 0600); e != nil {
			return e
		}
		if e := importSandboxResult(ctx, wt, path, m.Branch, credentialValues...); e != nil {
			return e
		}
	}
	r.ExitCode = result.Code
	return nil
}

func sandboxRepo(wt, raw string) (string, error) {
	if _, err := sandbox.RepoKey(raw); err == nil {
		return raw, nil
	}
	origin, err := command(wt, "git", "remote", "get-url", "origin")
	if err == nil {
		var path string
		if u, e := url.Parse(origin); e == nil && u.Host != "" {
			path = strings.TrimPrefix(u.Path, "/")
		} else if _, rest, ok := strings.Cut(origin, ":"); ok {
			path = rest
		}
		path = strings.TrimSuffix(path, ".git")
		if _, e := sandbox.RepoKey(path); e == nil {
			return path, nil
		}
	}
	if sandbox.Component(raw) == nil {
		return "local/" + raw, nil
	}
	return "", errors.New("sandbox: cannot determine owner/repo identity")
}
