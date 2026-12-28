package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"
	"github.com/hev/kit/internal/kit"
	"github.com/hev/kit/internal/termimg"
	"github.com/hev/kit/internal/version"
	"github.com/muesli/termenv"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

var kitCmd = &cobra.Command{
	Use:   "kit",
	Short: "Native Ergo agent harness",
	Long: `hev kit's native agent harness runs Ergo through the inference gateway or a local OpenAI-compatible server,
with a composable system prompt and first-class hev tools (dispatch, peers,
board, traces, status).

Type / to browse CLI commands. Run /cluster or /board search "swim failover"
directly and use Ctrl+O to expand command output. /review hands the terminal
to the review tool. /secrets accepts diagnostic commands only.

hev kit runs without permissions. It's your responsibility to secure your
compute.

Sign in with hev login or configure HEV_API_KEY or [kit].api_key_ref.
For offline inference, set HEV_KIT_LOCAL_BASE_URL or [kit.local].base_url.
See https://hevkit.com/docs/kit-harness.`,
	Args: cobra.NoArgs,
	RunE: runKit,
}

func init() {
	f := kitCmd.Flags()
	f.String("effort", "", "Reasoning effort: none, low, medium, high, or empty for the gateway default")
	f.String("model", "", "auto, gateway alias, local/<model>, or scope/<name>/<alias>; defaults to hev-core or the first local model")
	f.String("prompt", "", "Extra system prompt file appended to the composed prompt")
	f.String("once", "", "Run one non-interactive turn with this message and exit")
	f.Bool("show-mascot", false, "Print the mascot and exit")
	f.Bool("no-color", false, "Force the monochrome ASCII rendering")
	rootCmd.AddCommand(kitCmd)
}

// kitColor reports whether to render color: not --no-color, not NO_COLOR,
// and not TERM=dumb.
func kitColor(cmd *cobra.Command) bool {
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

func runKit(cmd *cobra.Command, _ []string) error {
	cmd.SilenceUsage = true
	out := cmd.OutOrStdout()
	color := kitColor(cmd)
	if show, _ := cmd.Flags().GetBool("show-mascot"); show {
		fmt.Fprintln(out, kit.RenderMascot(terminalWidth(out), color))
		return nil
	}
	if !color {
		lipgloss.SetColorProfile(termenv.Ascii)
	}
	cfg, err := kit.LoadConfig("")
	if err != nil {
		return err
	}
	modelFlag, _ := cmd.Flags().GetString("model")
	promptFlag, _ := cmd.Flags().GetString("prompt")
	once, _ := cmd.Flags().GetString("once")

	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt)
	defer stop()
	home, _ := os.UserHomeDir()
	cfg, err = offerKitOffline(ctx, cfg, kitOfflineOffer{
		interactive: kitInteractive(cmd.InOrStdin(), out), once: cmd.Flags().Changed("once"),
		in: cmd.InOrStdin(), out: out, configPath: kit.ConfigPath(),
		statePath: filepath.Join(home, ".hev", "kit", "offline-offer-dismissed"), probe: kit.ProbeLocalCapability,
	})
	if err != nil {
		return err
	}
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
	secrets := kit.ProviderSecrets(gateway)
	cwd, _ := os.Getwd()
	workspace := kit.WorkspaceName()
	host, _ := os.Hostname()
	composer := kit.PromptComposer{Cwd: cwd, ConfigPrompt: cfg.SystemPrompt, ExtraPath: promptFlag}
	liveContext := func(activeModel string) string {
		ws := workspace
		if ws == "" {
			ws = "default"
		}
		return fmt.Sprintf("host: %s\ncwd: %s\nworkspace: %s\nmodel: %s\nkit: %s\ndocs: %s\nllms_txt: %s\ntime: %s",
			host, cwd, ws, activeModel, version.String(), cfg.ResolvedDocsURL(), cfg.DocsLLMsURL(), time.Now().UTC().Format(time.RFC3339))
	}
	system, err := composer.Compose()
	if os.Getenv("HEV_PICK_RECEPTION") == "1" {
		system += "\n" + cfg.ReceptionPrompt(ctx, receptionPrompt)
	}
	if err != nil {
		return err
	}
	tools := kit.NewToolset(cwd, nil, secrets...)
	tools.DocsURL = cfg.ResolvedDocsURL()
	agent := kit.NewAgent(gateway, tools, model, system)
	if err := agent.SetEffort(effort); err != nil {
		return err
	}
	session, err := kit.OpenSession("", secrets...)
	if err != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "hev kit: session trace disabled: could not create the sessions directory")
		session = nil
	}
	defer session.Close()
	agent.LiveContext = func() string { return liveContext(agent.Model()) }
	agent.Session = session
	session.Write(kit.Record{Type: "meta", Model: model, Provider: agent.ProviderFor(model), Cwd: cwd,
		Content: "hev kit " + version.String()})

	if strings.TrimSpace(once) != "" {
		return runKitOnce(ctx, agent, once, out, cmd.ErrOrStderr())
	}
	imgEnv := termimg.Env{TTY: writerIsTTY(out), Color: color}
	images := termimg.NewRenderer(termimg.Options{Protocol: termimg.Detect(imgEnv), Tmux: termimg.InTmux(imgEnv)})
	tui := kit.NewTUI(kit.TUIOptions{
		Agent: agent, HevCommands: hevSlashCommands(rootCmd), Composer: composer, Version: version.String(),
		Cwd: cwd, Workspace: workspace, Color: color,
		Images: images, ImagineDir: kitImagineDir(),
	})
	closePeers, peerErr := tui.RegisterNativePeer(ctx)
	if peerErr != nil {
		fmt.Fprintln(cmd.ErrOrStderr(), "hev kit: native peers unavailable")
	}
	defer closePeers()
	_, err = tea.NewProgram(tui, tea.WithAltScreen(), tea.WithMouseCellMotion(), tea.WithReportFocus(), tea.WithContext(ctx)).Run()
	if teardown := tui.ImageTeardown(); teardown != "" {
		_, _ = io.WriteString(out, teardown)
	}
	if errors.Is(err, tea.ErrProgramKilled) || errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// kitImagineDir is where /imagine writes inside hev kit: ~/.hev/imagine, or
// a temp folder when there is no home.
func kitImagineDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".hev", "imagine")
	}
	return filepath.Join(os.TempDir(), "hev-imagine")
}

// hevSlashCommands derives the kit palette from the same commands as CLI help.
func hevSlashCommands(root *cobra.Command) []kit.HevSlashCommand {
	var commands []kit.HevSlashCommand
	for _, cmd := range root.Commands() {
		name := cmd.Name()
		switch name {
		case "serve", "collect", "browse", "kit", "init", "onboard", "hook", "completion", "help", "skills-preview":
			continue
		}
		if cmd.Hidden {
			continue
		}
		command := kit.HevSlashCommand{
			Name: name, Summary: cmd.Short, Group: cmd.GroupID,
			TakesArg: cmd.HasAvailableSubCommands() || cmd.HasLocalFlags() || cmd.DisableFlagParsing || strings.Contains(cmd.Use, " "),
		}
		switch name {
		case "cluster", "orchestrate", "traces", "cron", "service", "workspace":
			command.DefaultArgs = []string{"ls"}
		case "board":
			command.DefaultArgs = []string{"list"}
		case "review":
			command.Mode = kit.HevSlashTerminal
		case "secrets":
			command.Mode = kit.HevSlashGuarded
		}
		commands = append(commands, command)
	}
	return commands
}

// runKitOnce streams one turn: text to stdout, tool activity to stderr.
func runKitOnce(ctx context.Context, agent *kit.Agent, message string, out, errOut io.Writer) error {
	wroteText := false
	err := agent.Run(ctx, message, func(ev kit.Event) {
		switch ev.Kind {
		case kit.EventText:
			fmt.Fprint(out, ev.Text)
			wroteText = true
		case kit.EventToolStart:
			fmt.Fprintf(errOut, "· %s %s\n", ev.Call.Function.Name, ev.Call.Function.Arguments)
		case kit.EventToolResult:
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
