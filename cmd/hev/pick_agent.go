package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/kit"
	"github.com/spf13/cobra"
)

const receptionPrompt = "You are the workspace coordinator. In this high-trust workspace, dispatch bounded orders directly without asking for confirmation or a final context check, unless the user explicitly requests context review. Run hev ask for Kit capabilities. Use hev code search to locate workspace code, with --scope workspace across worktrees or --mode hybrid for semantic+lexical ranking. Practice XP-style pairing across models. Use peers send, hev review run or a fresh-context hev dispatch on another model to question designs and review work within this workspace."

func init() {
	rootCmd.AddCommand(&cobra.Command{Use: "pick-agent HARNESS [SESSION]", Hidden: true, Args: cobra.RangeArgs(1, 2), RunE: runPickerAgent})
	rootCmd.AddCommand(&cobra.Command{Use: "pick-history", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		store, err := traces("")
		if err != nil {
			return err
		}
		rows, err := store.ListSessionRows(500, []any{"start", "Gte", time.Now().AddDate(0, 0, -14).UnixMilli()})
		if err != nil {
			return err
		}
		enc := json.NewEncoder(cmd.OutOrStdout())
		for _, row := range rows {
			h := row.Harness
			if h == "claude_code" {
				h = "claude"
			}
			if h != "claude" && h != "codex" {
				continue
			}
			if err := enc.Encode([]string{h, row.SessionID, row.Workdir, row.Summary, time.UnixMilli(row.Start).Format("Jan 02 15:04"), "", row.FirstPromptShort, ""}); err != nil {
				return err
			}
		}
		return nil
	}})
}

func runPickerAgent(cmd *cobra.Command, args []string) error {
	if runtime.GOOS == "windows" {
		return errors.New("the tmux picker requires macOS or Linux")
	}
	w, err := currentWorkspace()
	if err != nil {
		return err
	}
	harness := args[0]
	binary := harness
	var flags []string
	prompt := receptionPrompt
	if harness == "claude" || harness == "pi" || harness == "codex" || harness == "agy" {
		prompt = pickerReceptionPrompt(cmd.Context())
	}
	switch harness {
	case "claude", "pi":
		flags = []string{"--append-system-prompt", prompt}
	case "codex":
		flags = []string{"-c", "developer_instructions=" + strconv.Quote(prompt)}
	case "agy":
		flags = []string{prompt}
	case "hev":
		binary, err = os.Executable()
		if err != nil {
			return err
		}
		flags = []string{"kit"}
	default:
		return errors.New("unsupported reception harness")
	}
	if len(args) == 2 {
		switch harness {
		case "claude":
			flags = append(flags, "--resume", args[1])
		case "codex":
			flags = append(flags, "resume", args[1])
		default:
			return errors.New("unsupported history harness")
		}
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), 15*time.Second)
	defer cancel()
	env, flags, err := dispatch.ReceptionLaunch(ctx, w.Name, harness, flags)
	if err != nil {
		return err
	}
	child := exec.Command(binary, flags...)
	child.Env = append(env, "HEV_PICK_RECEPTION=1")
	child.Env = child.Environ()
	return runSecretsChild(child)
}

// pickerReceptionPrompt always leaves reception usable, including without sign-in.
func pickerReceptionPrompt(ctx context.Context) string {
	cfg, err := kit.LoadConfig("")
	if err != nil {
		return receptionPrompt
	}
	return cfg.ReceptionPrompt(ctx, receptionPrompt)
}
