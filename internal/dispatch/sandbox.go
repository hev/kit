package dispatch

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/harness"
	"github.com/hev/kit/internal/sandbox"
	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/weave"
	"github.com/hev/kit/internal/workspace"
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
			if r.Error != "" {
				return receipt, errors.New(sandbox.Redact(r.Error))
			}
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
	if err := sandboxAdmission(m); err != nil {
		return err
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
	var signalReceived atomic.Value
	go func() {
		select {
		case <-ctx.Done():
		case sig := <-signals:
			signalReceived.Store(sig.String())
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
	// Setup files travel in the private runtime request, never host mounts.
	instructionSetup, e := sandboxInstructions(dir, m)
	if e != nil {
		return e
	}
	setup := instructionSetup + "mkdir -p /run/home; git config --global user.name 'Sandbox worker'; git config --global user.email 'sandbox@hev.invalid'; git checkout -B \"$1\"; printf '%s' \"$2\" > /run/order.md; shift 2; exec \"$@\""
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
	if dispatchtag.ValidTag(m.Tag) {
		scoped["HEV_DISPATCH_TAG"] = m.Tag
		scoped["HEV_RUN"] = m.Name
	}
	kitConfig, kitKey, e := sandboxKitConfig(m.WorkspaceName)
	if e != nil {
		return e
	}
	if kitKey != "" {
		values = append(values, kitKey)
		redactionValues = append(redactionValues, kitKey)
		scoped["HEV_CONFIG"] = "/run/home/.hev/config.toml"
	}
	credentialValues := []string{kitKey}
	for _, v := range scoped {
		values = append(values, v)
		credentialValues = append(credentialValues, v)
		redactionValues = append(redactionValues, v)
	}
	setup = sandboxKitSetup + setup
	output := &sandbox.Output{Writer: log, Values: values}
	defer output.Flush()
	argv := []string{"sh", "-c", setup, "sandbox", kitConfig, m.Branch, string(order), descriptor.Binary}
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
		if !r.Timeout && ctx.Err() != nil {
			sig, _ := signalReceived.Load().(string)
			if sig != "" {
				r.Signal = sig
			}
			if sig != "" && sig != "interrupt" && !exists(filepath.Join(dir, "stop")) {
				r.Interrupted = true
				r.ExitCode = 143
				markRecoveryInterrupted(dir, "run", m.Name, r.Start, m.SpanID, sig, "running", loadSchedule(dir).Rounds)
			} else {
				r.Stopped = true
			}
		}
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

// Resolve only the selected workspace binding; ambient HEV_API_KEY is never
// admitted. The default workspace retains the legacy top-level [kit] binding.
func sandboxKitConfig(name string) (string, string, error) {
	w, err := workspace.Named(workspaceOfRun(name))
	if err != nil {
		return "", "", err
	}
	kit := w.Kit
	if kit == nil && workspaceOfRun(name) == workspace.Default {
		var config struct {
			Kit *workspace.KitBinding `toml:"kit"`
		}
		_, err := toml.DecodeFile(workspace.ConfigPath(), &config)
		k := config.Kit
		if err != nil && !os.IsNotExist(err) {
			return "", "", errors.New("sandbox: cannot read kit binding")
		}
		if k != nil {
			kit = &workspace.KitBinding{API: k.API, Key: k.Key}
		}
	}
	if kit == nil || !strings.HasPrefix(kit.Key, "hev_") {
		return "", "", nil
	}
	return "\n[kit]\napi = " + strconv.Quote(kit.API) + "\nkey = " + strconv.Quote(kit.Key) + "\n", kit.Key, nil
}

// Apply recipe instructions after checkout, before starting the harness. Only
// verified bundle bytes travel; no host filesystem or instruction state does.
func sandboxInstructions(dir string, m Meta) (string, error) {
	if m.ContextBundle == nil {
		return "", nil
	}
	b, err := weave.LoadBundle(filepath.Join(dir, filepath.FromSlash(m.ContextBundle.Bundle)))
	if err != nil {
		return "", err
	}
	narrowed := map[string][]byte{}
	for _, f := range b.Files {
		if f.Selection != nil {
			narrowed[f.Path] = f.Data
		}
	}
	type instruction struct {
		Path     string
		Source   string
		Data     string
		Excluded bool
	}
	files := []instruction{}
	for _, f := range m.ContextBundle.Instructions {
		if f.Form != FormNarrowed && f.Form != FormExcluded {
			continue
		}
		if err := weave.CheckPath(f.Path); err != nil {
			return "", err
		}
		data := narrowed[f.Path]
		if f.Form == FormNarrowed && weave.Hash(data) != f.SHA256 {
			return "", errors.New("sandbox: narrowed instruction does not match context record")
		}
		files = append(files, instruction{f.Path, f.SourceSHA256, string(data), f.Form == FormExcluded})
	}
	payload, err := json.Marshal(files)
	if err != nil {
		return "", err
	}
	script := fmt.Sprintf(`import base64, hashlib, json, pathlib, subprocess
root = pathlib.Path.cwd()
for entry in json.loads(base64.b64decode('%s')):
    path = pathlib.Path(entry['Path'])
    if path.is_symlink() or root not in path.resolve().parents or hashlib.sha256(path.read_bytes()).hexdigest() != entry['Source']:
        raise ValueError('instruction source mismatch')
    subprocess.run(['git', 'update-index', '--skip-worktree', '--', entry['Path']], check=True, timeout=10)
    if entry['Excluded']:
        path.unlink()
    else:
        path.write_bytes(entry['Data'].encode())
`, base64.StdEncoding.EncodeToString(payload))
	return "python3 -c " + shellQuoteSandbox(script) + " || exit 1; ", nil
}
func shellQuoteSandbox(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }

func sandboxAdmission(m Meta) error {
	if m.Parent != "" || m.Every != "" || len(m.ShelfSkills) > 0 || m.Namespace != "" || len(m.HarnessWrapper) > 0 {
		return errors.New("sandbox: validators, schedules, host skills, namespaces and wrappers are not supported")
	}
	return nil
}

// The config is created by activation on /run tmpfs, after all snapshot capture.
// Keep the key out of the setup script itself and supply it as a runtime argument.
const sandboxKitSetup = "set -e; umask 077; chmod 600 /run/home/.hev/config.toml; printf '%s' \"$1\" >> /run/home/.hev/config.toml; shift; "
