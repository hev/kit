package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hooks"
	"github.com/hev/kit/internal/peers"
	"github.com/hev/kit/internal/peers/compat"
	"github.com/spf13/cobra"
)

// nativePeersEngine reports whether a call needs the native notification
// engine rather than the reference-compatible CLI: dispatch notifications set
// HEV_PEERS_ENGINE=native, and --inbox-only exists only there.
func nativePeersEngine(args []string) bool {
	if os.Getenv("HEV_PEERS_ENGINE") == "native" {
		return true
	}
	for _, arg := range args {
		if arg == "--inbox-only" {
			return true
		}
	}
	return false
}

// pinnedPeersArgs returns the peers argv when hev runs as a peers helper
// alias or as the hidden `hev peers-native` re-entry.
func pinnedPeersArgs(argv []string) ([]string, bool) {
	switch name := strings.TrimSuffix(filepath.Base(argv[0]), ".exe"); name {
	case "peers":
		return argv[1:], true
	case "peers-inbox-hook", "peers-runtime":
		return append([]string{strings.TrimPrefix(name, "peers-")}, argv[1:]...), true
	}
	if len(argv) > 1 && argv[1] == compat.NativeCommand {
		return argv[2:], true
	}
	return nil, false
}

// newPeersCommand builds `hev peers`. pinned callers (the helper aliases and
// their re-entrant calls) never forward to HEV_PEERS_BACKEND, and neither do
// inbox-hook and runtime, which only this implementation provides.
func newPeersCommand(pinned bool) *cobra.Command {
	c := &cobra.Command{Use: "peers [ls|read|send|close|wait|chat|role|inbox|search|history-sync|managed|beacon|inbox-hook|runtime]", Short: "List, read and message local or SSH agent peers", DisableFlagParsing: true, SilenceUsage: true, SilenceErrors: true, Long: compat.Usage}
	if pinned || os.Getenv("HEV_PEERS_BACKEND") == "" {
		c.Long += "\nPicker sessions keep their workspace across directory changes via @session-workspace."
	}
	c.RunE = func(c *cobra.Command, args []string) error {
		// Help never executes a backend; `peers chat --help` is the chat usage.
		for _, arg := range args {
			if (arg == "-h" || arg == "--help") && !(len(args) == 2 && args[0] == "chat") && !(len(args) > 0 && (args[0] == "hosts" || args[0] == "owner-key" || args[0] == "close")) {
				return c.Help()
			}
		}
		// Keep private input away from external backends, even when a
		// caller tries to prefix a history command with a sender override.
		history := func(a []string) bool {
			return len(a) > 0 && (a[0] == "search" || a[0] == "history-sync")
		}
		if history(args) {
			return runPeerHistory(c, args)
		}
		args, err := workspaceRawArgs(args)
		if err != nil {
			return err
		}
		// Move a leading sender override behind the action before choosing a backend.
		if len(args) >= 3 && args[0] == "--from" && !strings.HasPrefix(args[2], "-") {
			args = append(append([]string{args[2]}, args[:2]...), args[3:]...)
		} else if len(args) >= 2 && strings.HasPrefix(args[0], "--from=") && !strings.HasPrefix(args[1], "-") {
			args = append([]string{args[1], args[0]}, args[2:]...)
		}
		if history(args) {
			return errHistoryArgs
		}
		if len(args) > 0 && args[0] == "owner-key" {
			keys := newPeersOwnerKeyCommand()
			keys.SetArgs(args[1:])
			keys.SetIn(c.InOrStdin())
			keys.SetOut(c.OutOrStdout())
			keys.SetErr(c.ErrOrStderr())
			return keys.ExecuteContext(c.Context())
		}
		if len(args) > 0 && args[0] == "hosts" {
			hosts := newPeersHostsCommand()
			hosts.SetArgs(args[1:])
			hosts.SetIn(c.InOrStdin())
			hosts.SetOut(c.OutOrStdout())
			hosts.SetErr(c.ErrOrStderr())
			return hosts.ExecuteContext(c.Context())
		}
		selected, err := currentWorkspace()
		if err != nil {
			return err
		}
		scope, err := peersWorkspaceScope(selected)
		if err != nil {
			return err
		}
		if len(args) > 0 && args[0] == "close" {
			close := newPeersCloseCommand(scope)
			close.SetArgs(args[1:])
			close.SetOut(c.OutOrStdout())
			close.SetErr(c.ErrOrStderr())
			return close.ExecuteContext(c.Context())
		}
		listing := len(args) == 0 || strings.HasPrefix(args[0], "-") || args[0] == "ls" || args[0] == "list"
		engine := peers.New()
		layerAction := listing || len(args) > 0 && (args[0] == "send" || args[0] == "inbox" || args[0] == "chat")
		binding := len(args) > 1 && args[0] == "inbox" && args[1] == "bind-runtime"
		useLayer := engine.LayerEnabled() && layerAction && !binding
		if backend := os.Getenv("HEV_PEERS_BACKEND"); backend != "" && !useLayer && !pinned && !(listing && scope.Enabled) && !(len(args) > 0 && (args[0] == "inbox-hook" || args[0] == "runtime")) {
			if len(args) == 0 || strings.HasPrefix(args[0], "-") {
				args = append([]string{"ls"}, args...)
			} else if args[0] == "list" {
				args[0] = "ls"
			} else if args[0] == "show" {
				args[0] = "read"
			}
			child := exec.CommandContext(c.Context(), backend, args...)
			child.Stdin, child.Stdout, child.Stderr = c.InOrStdin(), c.OutOrStdout(), c.ErrOrStderr()
			return child.Run()
		}

		if useLayer || nativePeersEngine(args) && !(listing && scope.Enabled) && !binding {
			engine.Scope = scope
			return engine.Run(c.Context(), args, c.InOrStdin(), c.OutOrStdout(), c.ErrOrStderr())
		}
		if len(args) > 0 && (args[0] == "list" || args[0] == "show") {
			args = append([]string{map[string]string{"list": "ls", "show": "read"}[args[0]]}, args[1:]...)
		}
		scope.Dispatch = func(action, name, note string) (string, error) {
			q := dispatch.Request{Action: action, Name: name, Note: note}
			if scope.Enabled {
				q.WorkspaceName = selected.Name
			}
			r, err := dispatch.Handle(q)
			return r.Log, err
		}
		if code := compat.MainScoped(args, c.InOrStdin(), c.OutOrStdout(), c.ErrOrStderr(), func(m compat.Message) {
			hooks.ObservePeerMessage(c.Context(), hooks.PeerMessage{
				Activity: hooks.Activity{Host: m.Host, ID: m.ID, Cwd: m.Cwd},
				From:     m.From, To: m.To, Chat: m.Chat, Kind: m.Kind, ReplyTo: m.ReplyTo,
			}, m.Text)
		}, scope); code != 0 {
			return &commandExit{code}
		}
		return nil
	}
	return c
}

func newPeersCloseCommand(scope compat.Scope) *cobra.Command {
	var dryRun, asJSON bool
	c := &cobra.Command{
		Use:           "close SESSION... [--dry-run] [--json]",
		Short:         "Close local tmux sessions and notify their orchestrators",
		Args:          cobra.MinimumNArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(c *cobra.Command, args []string) error {
			return runPeersClose(c, peers.New(), args, dryRun, asJSON, scope)
		},
	}
	c.Flags().BoolVar(&dryRun, "dry-run", false, "Show planned notices and closes")
	c.Flags().BoolVar(&asJSON, "json", false, "Print structured results")
	return c
}
