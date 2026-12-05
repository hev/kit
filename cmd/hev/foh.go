package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/hev/kit/internal/foh"
	"github.com/hev/kit/internal/version"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var fohCmd = &cobra.Command{
	Use:     "kit",
	Aliases: []string{"foh"},
	Short:   "Native hev core agent harness",
	Long: `hev kit's native agent harness runs hev core through the inference gateway
with first-class hev tools (dispatch, peers, board, traces, status).

hev core models (hev-core, hev-core-mantle/outer/inner) use the hosted
kit-default-v1 profile, managed by the service: hev kit sends that profile name
and a small, non-secret workspace context (host, workspace, kit version,
project folder name, docs links, time) and no system prompt of its own. Other
models use the local system prompt composed from the built-in base,
AGENTS.md and MISSION.md, ~/.config/hev/foh-prompt.md, [foh].system_prompt
and --prompt. /prompt shows which applies.

Type / to browse CLI commands. Run /cluster or /board search "swim failover"
directly and use Ctrl+O to expand command output. /review hands the terminal
to the review tool. /secrets accepts diagnostic commands only.

hev kit runs without permissions. It's your responsibility to secure your
compute.

Sign in with hev login or configure HEV_API_KEY or [foh].api_key_ref.
See https://hevkit.com/docs/foh-harness.`,
	Args: cobra.NoArgs,
	RunE: runFOH,
}

func init() {
	f := fohCmd.Flags()
	f.String("effort", "", "Reasoning effort: none, low, medium, high, or empty for the gateway default")
	f.String("model", "", "auto, gateway alias, or scope/<name>/<alias>; defaults to hev-core")
	f.String("prompt", "", "Extra system prompt file appended to the local prompt (models outside hev core)")
	f.String("once", "", "Run one non-interactive turn with this message and exit")
	f.Bool("show-mascot", false, "Print the mascot and exit")
	f.Bool("no-color", false, "Force the monochrome ASCII rendering")
	rootCmd.AddCommand(fohCmd)
}

// fohColor reports whether to render color: not --no-color, not NO_COLOR,
// and not TERM=dumb.
func fohColor(cmd *cobra.Command) bool {
	if noColor, _ := cmd.Flags().GetBool("no-color"); noColor {
		return false
	}
	// Piped output keeps color so --show-mascot can be captured.
	return os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"
}

func terminalWidth(out io.Writer) int {
	if f, ok := out.(*os.File); ok {
		if w, _, err := term.GetSize(int(f.Fd())); err == nil {
			return w
		}
	}
	return 0
}

func runFOH(cmd *cobra.Command, _ []string) error {
	cmd.SilenceUsage = true
	out := cmd.OutOrStdout()
	color := fohColor(cmd)
	if show, _ := cmd.Flags().GetBool("show-mascot"); show {
		fmt.Fprintln(out, foh.RenderMascot(terminalWidth(out), color))
		return nil
	}
	if !color {
		lipgloss.SetColorProfile(termenv.Ascii)
	}
	cfg, err := foh.LoadConfig("")
	if err != nil {
		return err
	}
	modelFlag, _ := cmd.Flags().GetString("model")
	promptFlag, _ := cmd.Flags().GetString("prompt")
	once, _ := cmd.Flags().GetString("once")

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()
	model, err := cfg.ResolveModel(modelFlag)
	if err != nil {
		return err
	}
	gateway, err := cfg.Gateway(ctx)
	if err != nil {
		return err
	}
	effort := cfg.Effort
	if cmd.Flags().Changed("effort") {
		effort, _ = cmd.Flags().GetString("effort")
	}
	secrets := foh.ProviderSecrets(gateway)
	cwd, _ := os.Getwd()
	workspace := foh.WorkspaceName()
	host, _ := os.Hostname()
	composer := foh.PromptComposer{Cwd: cwd, ConfigPrompt: cfg.SystemPrompt, ExtraPath: promptFlag}
	// hev core sends the sanitized form of this as workspace_context (no
	// cwd path); other aliases see its text in the newest user message.
	liveContext := func(activeModel string) foh.WorkspaceContext {
		ws := workspace
		if ws == "" {
			ws = "default"
		}
		return foh.WorkspaceContext{Host: host, Cwd: cwd, Workspace: ws, Model: activeModel, KitVersion: version.String(),
			DocsURL: cfg.ResolvedDocsURL(), LLMsTxtURL: cfg.DocsLLMsURL(), Time: time.Now().UTC().Format(time.RFC3339)}
	}
	system, err := composer.Compose()
	if err != nil {
		return err
	}
	tools := foh.NewToolset(cwd, nil, secrets...)
	tools.DocsURL = cfg.ResolvedDocsURL()
	agent := foh.NewAgent(gateway, tools, model, system)
	if err := agent.SetEffort(effort); err != nil {
		return err
	}
	session, err := foh.OpenSession("", secrets...)
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "hev foh: session trace disabled: could not create the sessions directory")
		session = nil
	}
	defer session.Close()
	agent.LiveContext = func() foh.WorkspaceContext { return liveContext(agent.Model()) }
	agent.Session = session
	session.Write(foh.Record{Type: "meta", Model: model, Provider: agent.ProviderFor(model), Cwd: cwd,
		Content: "hev foh " + version.String()})

	if strings.TrimSpace(once) != "" {
		return runFOHOnce(ctx, agent, once, out, cmd.ErrOrStderr())
	}
	tui := foh.NewTUI(foh.TUIOptions{
		Agent: agent, HevCommands: hevSlashCommands(rootCmd), Composer: composer, Version: version.String(),
		Cwd: cwd, Workspace: workspace, Color: color,
	})
	closePeers, peerErr := tui.RegisterNativePeer(ctx)
	if peerErr != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "hev kit: native peers unavailable")
	}
	defer closePeers()
	_, err = tea.NewProgram(tui, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithContext(ctx)).Run()
	if errors.Is(err, tea.ErrProgramKilled) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// hevSlashCommands derives the kit palette from the same commands as CLI help.
func hevSlashCommands(root *cobra.Command) []foh.HevSlashCommand {
	var commands []foh.HevSlashCommand
	for _, cmd := range root.Commands() {
		name := cmd.Name()
		switch name {
		case "serve", "collect", "browse", "kit", "foh", "init", "onboard", "hook", "completion", "help", "skills-preview":
			continue
		}
		if cmd.Hidden {
			continue
		}
		command := foh.HevSlashCommand{
			Name: name, Summary: cmd.Short, Group: cmd.GroupID,
			TakesArg: cmd.HasAvailableSubCommands() || cmd.HasLocalFlags() || cmd.DisableFlagParsing || strings.Contains(cmd.Use, " "),
		}
		switch name {
		case "cluster", "orchestrate", "traces", "cron", "service", "workspace":
			command.DefaultArgs = []string{"ls"}
		case "board":
			command.DefaultArgs = []string{"list"}
		case "review":
			command.Mode = foh.HevSlashTerminal
		case "secrets":
			command.Mode = foh.HevSlashGuarded
		}
		commands = append(commands, command)
	}
	return commands
}

// runFOHOnce streams one turn: text to stdout, tool activity to stderr.
func runFOHOnce(ctx context.Context, agent *foh.Agent, message string, out, errOut io.Writer) error {
	wroteText := false
	err := agent.Run(ctx, message, func(ev foh.Event) {
		switch ev.Kind {
		case foh.EventText:
			fmt.Fprint(out, ev.Text)
			wroteText = true
		case foh.EventToolStart:
			fmt.Fprintf(errOut, "· %s %s\n", ev.Call.Function.Name, ev.Call.Function.Arguments)
		case foh.EventToolResult:
			if ev.Result.Card != nil {
				fmt.Fprintf(errOut, "◆ %s %s: %s\n", ev.Result.Card.Tool, ev.Result.Card.Action, ev.Result.Card.Summary)
			} else if ev.Result.IsError {
				fmt.Fprintf(errOut, "  ✗ %s\n", firstLine(ev.Result.Content))
			}
		}
	})
	if wroteText {
		fmt.Fprintln(out)
	}
	return err
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return line
}
