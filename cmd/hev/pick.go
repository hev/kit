package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/hev/kit/internal/workspace"
	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newPickerCommand("pick", "Open the workspace session picker"), newPickerCommand("wall", "Mirror live agent panes and dispatch logs"))
}

var errPickerMissing = errors.New("hev-pick is required (brew install hev/tap/hev-pick)")

func pickerBinary(hev string) (string, error) {
	if path, err := exec.LookPath(filepath.Join(filepath.Dir(hev), "hev-pick")); err == nil {
		return path, nil
	}
	if path, err := exec.LookPath("hev-pick"); err == nil {
		return path, nil
	}
	return "", errPickerMissing
}

func newPickerCommand(name, short string) *cobra.Command {
	return &cobra.Command{Use: name + " [options]", Short: short, DisableFlagParsing: true, SilenceUsage: true, RunE: func(cmd *cobra.Command, args []string) error {
		if runtime.GOOS == "windows" {
			return errors.New("the tmux picker requires macOS or Linux")
		}
		if name == "wall" && (len(args) == 0 || args[0] != "--help" && args[0] != "-h") {
			args = append([]string{"--wall"}, args...)
		}
		child, err := installedPicker(cmd.Context(), args)
		if err != nil {
			return err
		}
		if child == nil {
			return errPickerMissing
		}
		return runSecretsChild(child)
	}}
}

// Onboarding opens the same configured binary when available and otherwise
// prints next steps. Registering the CLI command alone does not install it.
func installedPicker(ctx context.Context, args []string) (*exec.Cmd, error) {
	if runtime.GOOS == "windows" {
		return nil, nil
	}
	hev, err := os.Executable()
	if err != nil {
		return nil, err
	}
	path, err := pickerBinary(hev)
	if errors.Is(err, errPickerMissing) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	child := exec.CommandContext(ctx, path, args...)
	child.Env, err = pickerEnv(hev)
	if err != nil {
		return nil, err
	}
	child.Env = child.Environ()
	return child, nil
}

// Project only display settings into the picker and its fzf callbacks. Never
// serialize the entire workspace (it can contain API keys).
func pickerEnv(hev string) ([]string, error) {
	path, err := filepath.Abs(workspace.ConfigPath())
	if err != nil {
		return nil, err
	}
	cfg, err := workspace.Read(path)
	if err != nil {
		return nil, err
	}
	cwd, _ := os.Getwd()
	current, err := cfg.Resolve("", cwd)
	if err != nil {
		return nil, err
	}
	base := cfg.Workspaces[workspace.Default]
	defaults := map[string]string{
		"TMUX_FOH_DIR": workspace.Expand(base.Dir), "TMUX_HEV_COLOR": workspace.Color(base.Color),
		"TMUX_CLIENTS": "", "TMUX_ARCHIVE": "", "TMUX_TABLES": "", "TMUX_THEME_COLORS": "", "TMUX_FOH_PLACES": "", "TMUX_FREQUENTS": "",
	}
	if os.Getenv("TMUX_PICKER_SCRIPT_DIR") == "" {
		defaults["TMUX_FOH_LAUNCHER"] = "@kit"
		defaults["TMUX_HIDE_KILL_AI"] = "1"
		defaults["TMUX_AGENTS"] = "claude codex pi agy hev"
	}
	add := func(name string, p workspace.Project, key string) {
		if !workspace.ValidName(name) || strings.ContainsAny(p.Dir+p.Icon, "\r\n\t") {
			return
		}
		if p.Dir != "" {
			defaults[key] += name + " " + p.Dir + "\n"
			if p.Icon != "" {
				defaults["TMUX_TABLES"] += name + " " + p.Icon + " " + p.Dir + "\n"
			}
		}
		defaults["TMUX_THEME_COLORS"] += name + " " + workspace.Color(p.Color) + "\n"
	}
	for _, n := range slices.Sorted(maps.Keys(cfg.Workspaces)) {
		if n == workspace.Default {
			continue
		}
		w := cfg.Workspaces[n]
		key := "TMUX_CLIENTS"
		if w.Archived {
			key = "TMUX_ARCHIVE"
		}
		add(n, w.Project, key)
	}
	for _, n := range slices.Sorted(maps.Keys(base.Projects)) {
		add(n, base.Projects[n], "TMUX_FOH_PLACES")
	}
	for _, n := range slices.Sorted(maps.Keys(cfg.Pick.Frequents)) {
		add(n, workspace.Project{Dir: cfg.Pick.Frequents[n]}, "TMUX_FREQUENTS")
	}
	env := append(os.Environ(), "HEV_PICK_HEV="+hev, "HEV_CONFIG="+path, "HEV_PICK_INITIAL="+current.Name)
	for k, v := range defaults {
		if _, ok := os.LookupEnv(k); !ok {
			env = append(env, k+"="+v)
		}
	}
	if os.Getenv("TMUX_PICKER_SCRIPT_DIR") == "" {
		socket, _, _ := strings.Cut(os.Getenv("TMUX"), ",")
		if socket == "" {
			socket = filepath.Join(os.Getenv("TMUX_TMPDIR"), "default")
		}
		key := sha256.Sum256([]byte(path + "\x00" + socket))
		env = append(env, fmt.Sprintf("HEV_PICK_STATE=%x", key[:12]))
	}
	return env, nil
}
