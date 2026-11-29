package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

// replaySource is where a replay's context came from.
type replaySource struct {
	Context *dispatch.ArchivedContext
	// Run and Host name the run a run reference resolved to; Host is also
	// the replay's default target.
	Run, Host string
	Attempt   int
}

func newDispatchReplay(load func() (dispatch.Config, error), configPath, host *string, asJSON *bool) *cobra.Command {
	var attempt int
	var base, harnessName, model, name string
	var allowDrift, dryRun bool
	c := &cobra.Command{
		Use:   "replay RUN|DIGEST",
		Short: "Dispatch a fresh run with the exact context an earlier run was given",
		Long: `Reconstruct an order from an archived dispatch context and dispatch it.

RUN is [HOST/]NAME (with --attempt N for an earlier attempt); DIGEST is a
context digest or an unambiguous prefix of at least 8 hex digits, as
hev traces ls --context prints it. The context comes from this machine's
archive, the workspace's Layer mirror or, for a run, the run's host, which
falls back to the run record when the run predates the archive. It is
verified before anything is sent.

The replay is based on the recorded workspace_base commit and carries the
pinned recipe, so the worker gets the same narrowed context; the target
refuses to launch if the rebuilt bundle's digest differs. --base moves the
replay to another ref, which can change the context, so it needs
--allow-drift. --host, --harness, --model and --name override the original
for A/B comparisons. --dry-run prints the order instead of sending it.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if attempt < 0 {
				return fmt.Errorf("--attempt must be a positive attempt number")
			}
			src, err := findReplaySource(cmd.Context(), load, args[0], attempt)
			if err != nil {
				return err
			}
			target := *host
			if target == "" {
				target = src.Host
			}
			rp, err := dispatch.BuildReplay(src.Context, dispatch.ReplayOptions{Name: name, Host: target, Harness: harnessName, Model: model, Base: base, AllowDrift: allowDrift})
			if err != nil {
				return err
			}
			if dryRun {
				return printReplay(cmd, src, rp, *asJSON)
			}
			cfg, err := load()
			if err != nil {
				return err
			}
			o, err := dispatch.Parse(rp.Order)
			if err != nil {
				return err
			}
			if o.Host == "" {
				if o.Host, err = dispatch.SelectQueueHost(cfg, dispatch.Inventory(cfg, "")); err != nil {
					return err
				}
			}
			if err := cfg.SelectedWorkspace.RequireHost(o.Host); err != nil {
				return err
			}
			h, ok := cfg.Hosts[o.Host]
			if !ok {
				return fmt.Errorf("unknown or missing host %s", o.Host)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Replaying context %s on %s at %s\n", shortDigest(rp.Digest), o.Host, shortDigest(rp.Base))
			return startDispatch(cmd, cfg, h, o, rp.Order, *configPath, "", "")
		},
	}
	c.Flags().IntVar(&attempt, "attempt", 0, "replay this attempt of RUN (default the current one)")
	c.Flags().StringVar(&base, "base", "", "base ref instead of the recorded workspace_base (needs --allow-drift)")
	c.Flags().StringVar(&harnessName, "harness", "", "harness instead of the original")
	c.Flags().StringVar(&model, "model", "", "model instead of the original")
	c.Flags().StringVar(&name, "name", "", "run name (default NAME-replay-YYYYMMDD-HHMMSS)")
	c.Flags().BoolVar(&allowDrift, "allow-drift", false, "launch even if the rebuilt context's digest differs")
	c.Flags().BoolVar(&dryRun, "dry-run", false, "print the reconstructed order instead of dispatching it")
	return c
}

// findReplaySource resolves RUN|DIGEST. A hex reference is a digest when
// the archive or mirror has it; one that also names a run is ambiguous only
// if both resolve, and the digest wins unless --attempt asks for a run.
func findReplaySource(ctx context.Context, load func() (dispatch.Config, error), ref string, attempt int) (replaySource, error) {
	if attempt == 0 && dispatch.LooksLikeDigest(ref) {
		a, err := dispatch.FindContext(ref)
		if err == nil {
			return replaySource{Context: a}, nil
		}
		if !errors.Is(err, dispatch.ErrContextNotFound) || !dispatch.ValidName(ref) {
			return replaySource{}, err
		}
	}
	hostName, name, err := dispatch.SplitRunAddress(ref)
	if err != nil {
		return replaySource{}, fmt.Errorf("%q is neither an archived context digest nor a run: %w", ref, err)
	}
	cfg, err := load()
	if err != nil {
		return replaySource{}, err
	}
	hostName, h, err := locateDispatchRun(cfg, hostName, name)
	if err != nil {
		return replaySource{}, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = dispatch.WorkspaceContext(ctx, cfg.SelectedWorkspace)
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	r, err := dispatch.RPC(ctx, h, dispatch.Request{Action: "context-fetch", Name: name, Attempt: attempt})
	if err != nil {
		return replaySource{}, fmt.Errorf("%s/%s: %w", hostName, name, err)
	}
	if len(r.ContextArchive) == 0 {
		return replaySource{}, fmt.Errorf("%s/%s: the host returned no context (it may predate hev dispatch replay)", hostName, name)
	}
	a, err := dispatch.Unseal(r.ContextArchive, "")
	if err != nil {
		return replaySource{}, fmt.Errorf("%s/%s: %w", hostName, name, err)
	}
	// Keep a verified copy here too; one that cannot be archived is still
	// replayed from memory.
	stored := *a
	_, _, _ = dispatch.StoreContext(dispatch.ContextArchiveDir(), &stored)
	return replaySource{Context: a, Run: name, Host: hostName, Attempt: attempt}, nil
}

func printReplay(cmd *cobra.Command, src replaySource, rp dispatch.Replay, asJSON bool) error {
	w := cmd.OutOrStdout()
	if asJSON {
		out := struct {
			dispatch.Replay
			SourceRun     string `json:"source_run,omitempty"`
			SourceHost    string `json:"source_host,omitempty"`
			SourceAttempt int    `json:"source_attempt,omitempty"`
			Verified      bool   `json:"verified"`
		}{rp, src.Run, src.Host, src.Attempt, true}
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		return enc.Encode(out)
	}
	from := "the context archive"
	if src.Run != "" {
		from = "run " + src.Host + "/" + src.Run
		if src.Attempt > 0 {
			from += fmt.Sprintf(" attempt %d", src.Attempt)
		}
	}
	target := rp.Host
	if target == "" {
		target = "(chosen at dispatch from free hosts)"
	}
	fmt.Fprintf(w, "Replay %s (dry run; nothing sent)\n", rp.Name)
	fmt.Fprintf(w, "  context %s, verified, from %s\n", rp.Digest, from)
	fmt.Fprintf(w, "  target host %s\n", target)
	fmt.Fprintf(w, "  base %s (recorded workspace_base %s)\n", rp.Base, defaultString(rp.WorkspaceBase, "none"))
	fmt.Fprintf(w, "  recipe sha256 %s, carried in the order\n", rp.RecipeSHA256)
	model := rp.Harness
	if rp.Model != "" {
		model += " " + rp.Model
	}
	fmt.Fprintf(w, "  harness %s, repo %s\n", model, rp.Repo)
	if rp.ExpectDigest != "" {
		fmt.Fprintf(w, "  the target refuses to launch unless the rebuilt context is %s\n", shortDigest(rp.ExpectDigest))
	} else {
		fmt.Fprintln(w, "  drift allowed: the target launches whatever context the base rebuilds")
	}
	fmt.Fprintf(w, "\n%s", rp.Order)
	return nil
}
