package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	slackapi "github.com/hev/kit/internal/slack"
	"github.com/hev/kit/internal/workspace"
	"github.com/spf13/cobra"
)

// newSlackManager is replaced in tests.
var newSlackManager = slackapi.DefaultManager

// slackCommandTimeout bounds one hev slack command, every API call included.
const slackCommandTimeout = 3 * time.Minute

func init() { rootCmd.AddCommand(newSlackCommand()) }

func newSlackCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "slack",
		Short: "Manage each workspace's Slack app declaratively",
		Long: `Each workspace owns one Slack app (bot) and named channels, declared in
[workspaces.<name>.slack] of ~/.hev/config.toml. The org's App Configuration
token ([slack.orgs.<org>] config_token or refresh_token, secret references)
lets hev slack apply create and update the app from that table.`,
	}
	var asJSON bool
	manifest := &cobra.Command{
		Use:   "manifest",
		Short: "Print the workspace's compiled Slack App Manifest (offline)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, names, err := slackTargets(false, false)
			if err != nil {
				return err
			}
			m, err := slackapi.Compile(names[0], cfg.Workspaces[names[0]])
			if err != nil {
				return err
			}
			_, err = cmd.OutOrStdout().Write(m.JSON())
			return err
		},
	}
	diff := &cobra.Command{
		Use:   "diff",
		Short: "Compare the live Slack app with the workspace's table",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSlack(cmd, false, true, asJSON, func(ctx context.Context, m *slackapi.Manager, cfg workspace.Config, name string) (slackapi.Result, error) {
				return m.DiffLive(ctx, cfg, name)
			})
		},
	}
	var all, dryRun bool
	apply := &cobra.Command{
		Use:   "apply",
		Short: "Create or update the workspace's Slack app, icon and check its bot",
		Long: `apply validates the compiled manifest, creates the app when app_id is
empty (writing app_id back to config.toml) or updates it when the live
manifest drifted, sets the icon when it changed, then checks the bot token
and each channel's membership. --dry-run validates and reports only.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSlack(cmd, all, true, asJSON, func(ctx context.Context, m *slackapi.Manager, cfg workspace.Config, name string) (slackapi.Result, error) {
				return m.Apply(ctx, cfg, name, dryRun)
			})
		},
	}
	apply.Flags().BoolVar(&all, "all", false, "Apply every workspace with an org")
	apply.Flags().BoolVar(&dryRun, "dry-run", false, "Validate and report without changing anything")
	status := &cobra.Command{
		Use:   "status",
		Short: "Show the workspace's app, channels, bot token and membership",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSlack(cmd, all, false, asJSON, func(ctx context.Context, m *slackapi.Manager, cfg workspace.Config, name string) (slackapi.Result, error) {
				return m.Status(ctx, cfg, name)
			})
		},
	}
	status.Flags().BoolVar(&all, "all", false, "Every workspace with a Slack table")
	for _, c := range []*cobra.Command{diff, apply, status} {
		c.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	}
	root.AddCommand(manifest, diff, apply, status)
	return root
}

// slackTargets is the selected workspace, or with all every active
// workspace with a Slack table (and an org when needOrg).
func slackTargets(all, needOrg bool) (workspace.Config, []string, error) {
	cfg, err := workspace.Read(workspace.ConfigPath())
	if err != nil {
		return cfg, nil, err
	}
	if !all {
		sel, err := currentWorkspace()
		if err != nil {
			return cfg, nil, err
		}
		return cfg, []string{sel.Name}, nil
	}
	var names []string
	for _, name := range slices.Sorted(maps.Keys(cfg.Workspaces)) {
		w := cfg.Workspaces[name]
		if w.Archived || w.Slack == nil || (needOrg && w.Slack.Org == "") {
			continue
		}
		names = append(names, name)
	}
	if len(names) == 0 {
		return cfg, nil, errors.New("no workspace has a [workspaces.<name>.slack] table")
	}
	return cfg, names, nil
}

type slackAction func(context.Context, *slackapi.Manager, workspace.Config, string) (slackapi.Result, error)

func runSlack(cmd *cobra.Command, all, needOrg, asJSON bool, act slackAction) error {
	cfg, names, err := slackTargets(all, needOrg)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), slackCommandTimeout)
	defer cancel()
	m := newSlackManager()
	var results []slackapi.Result
	var failed []string
	out := cmd.OutOrStdout()
	for _, name := range names {
		res, err := act(ctx, m, cfg, name)
		if err != nil {
			failed = append(failed, name)
			if asJSON {
				res.Notes = append(res.Notes, "error: "+err.Error())
			} else {
				fmt.Fprintf(cmd.ErrOrStderr(), "%s: %v\n", name, err)
			}
			if !all {
				if asJSON {
					_ = json.NewEncoder(out).Encode(res)
				}
				return err
			}
		}
		if err == nil && !asJSON {
			printSlackResult(out, res)
		}
		results = append(results, res)
		// A later workspace sees an app_id this run wrote.
		if res.Action == slackapi.ActionCreated {
			if fresh, rerr := workspace.Read(workspace.ConfigPath()); rerr == nil {
				cfg = fresh
			}
		}
	}
	if asJSON {
		enc := json.NewEncoder(out)
		enc.SetIndent("", "  ")
		if all {
			if err := enc.Encode(results); err != nil {
				return err
			}
		} else if err := enc.Encode(results[0]); err != nil {
			return err
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("slack: failed for %s", strings.Join(failed, ", "))
	}
	return nil
}

func jsonValue(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprint(v)
	}
	return string(b)
}

func printSlackResult(w io.Writer, r slackapi.Result) {
	app := r.AppID
	if app == "" {
		app = "(no app yet)"
	}
	switch r.Action {
	case slackapi.ActionCreated:
		fmt.Fprintf(w, "%s: created Slack app %s\n  install it once: %s\n", r.Workspace, r.AppID, r.InstallURL)
	case slackapi.ActionUpdated:
		fmt.Fprintf(w, "%s: updated Slack app %s\n", r.Workspace, r.AppID)
	case slackapi.ActionUnchanged:
		fmt.Fprintf(w, "%s: Slack app %s matches config.toml\n", r.Workspace, r.AppID)
	case slackapi.ActionWouldCreate:
		fmt.Fprintf(w, "%s: manifest valid; would create a Slack app (dry run)\n", r.Workspace)
	case slackapi.ActionWouldUpdate:
		fmt.Fprintf(w, "%s: manifest valid; would update Slack app %s (dry run)\n", r.Workspace, r.AppID)
	case slackapi.ActionNotCreated:
		fmt.Fprintf(w, "%s: not created yet; run hev slack apply -w %s\n", r.Workspace, r.Workspace)
	case slackapi.ActionInSync:
		fmt.Fprintf(w, "%s: Slack app %s matches config.toml\n", r.Workspace, r.AppID)
	case slackapi.ActionDrift:
		fmt.Fprintf(w, "%s: Slack app %s differs from config.toml (live -> desired):\n", r.Workspace, r.AppID)
	default:
		caps := strings.Join(r.Capabilities, ",")
		if caps == "" {
			caps = "none"
		}
		org := r.Org
		if org == "" {
			org = "(none)"
		}
		fmt.Fprintf(w, "%s: org %s, app %s, capabilities %s\n", r.Workspace, org, app, caps)
	}
	if r.Action != slackapi.ActionDrift && len(r.Changes) > 0 {
		fmt.Fprintln(w, "  manifest changes (live -> desired):")
	}
	for _, c := range r.Changes {
		fmt.Fprintf(w, "    %s: %s -> %s\n", c.Path, jsonValue(c.Live), jsonValue(c.Desired))
	}
	if r.ReinstallURL != "" {
		fmt.Fprintf(w, "  scopes changed; reinstall: %s\n", r.ReinstallURL)
	}
	if ic := r.Icon; ic != nil {
		switch ic.Status {
		case "failed":
			fmt.Fprintf(w, "  icon %s: not set (%s); set it by hand at %s\n", ic.Source, ic.Error, ic.FixURL)
		default:
			fmt.Fprintf(w, "  icon %s: %s\n", ic.Source, ic.Status)
			if ic.Error != "" {
				fmt.Fprintf(w, "    %s\n", ic.Error)
			}
		}
	}
	if h := r.Health; h != nil {
		switch h.Token {
		case "resolved":
			fmt.Fprintf(w, "  bot @%s (%s): token resolved\n", h.Bot, h.BotUserID)
		case "unset":
			fmt.Fprintln(w, "  bot token: not configured (set token = \"secret://...\" after installing)")
		default:
			fmt.Fprintf(w, "  bot token: %s: %s\n", h.Token, h.Error)
		}
		for _, c := range h.Channels {
			caps := strings.Join(c.Capabilities, ",")
			if caps == "" {
				caps = "none"
			}
			line := fmt.Sprintf("  channel %s %s [%s", c.Role, c.ID, caps)
			if len(c.Kinds) > 0 {
				line += " " + strings.Join(c.Kinds, ",")
			}
			line += "]"
			switch {
			case c.Error != "":
				line += ": " + c.Error
			case c.Member != nil && *c.Member:
				line += ": member"
			case c.Member != nil:
				line += ": not a member: " + c.Action
			}
			fmt.Fprintln(w, line)
		}
	}
	for _, n := range r.Notes {
		fmt.Fprintf(w, "  note: %s\n", n)
	}
}
