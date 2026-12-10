package main

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/hev/kit/internal/dispatch"
	sbx "github.com/hev/kit/internal/sandbox"
	"github.com/spf13/cobra"
)

func init() { rootCmd.AddCommand(newSandboxCommand()) }
func newSandboxCommand() *cobra.Command {
	c := &cobra.Command{Use: "sandbox", Short: "Build and manage disposable Firecracker workers"}
	var profile string
	build := &cobra.Command{Use: "build", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return sbx.DefaultStore().Build(cmd.Context(), profile)
	}}
	build.Flags().StringVar(&profile, "profile", "default", "Toolchain profile")
	var repo, base, dir, warmProfile string
	warm := &cobra.Command{Use: "warm", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return sbx.DefaultStore().Warm(cmd.Context(), repo, base, warmProfile, dir)
	}}
	warm.Flags().StringVar(&repo, "repo", "", "owner/repo")
	warm.Flags().StringVar(&base, "base", "", "Base branch")
	warm.Flags().StringVar(&dir, "dir", ".", "Repository checkout")
	warm.Flags().StringVar(&warmProfile, "profile", "default", "Toolchain profile")
	warm.MarkFlagRequired("repo")
	warm.MarkFlagRequired("base")
	var asJSON bool
	var host, config string
	ls := &cobra.Command{Use: "ls", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		var inv sbx.Inventory
		var e error
		if host != "" {
			cfg, err := dispatch.Load(config)
			if err != nil {
				return err
			}
			h, ok := cfg.Hosts[host]
			if !ok {
				return fmt.Errorf("sandbox: unknown host")
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), time.Minute)
			defer cancel()
			r, err := dispatch.RPC(ctx, h, dispatch.Request{Action: "list"})
			if err != nil {
				return err
			}
			if r.Sandboxes == nil {
				return fmt.Errorf("sandbox: remote host does not support sandbox inventory")
			}
			inv = *r.Sandboxes
		} else {
			inv, e = sbx.DefaultStore().List()
			if e != nil {
				return e
			}
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(inv)
		}
		for _, a := range inv.Active {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\t%ds\n", a.ID, a.Repo, a.Size, a.State, a.AgeSeconds)
		}
		for _, s := range inv.Snapshots {
			name := s.Profile
			if s.Repo != "" {
				name = s.Repo + "@" + s.Base
			}
			fmt.Fprintf(cmd.OutOrStdout(), "snapshot\t%s\t%s\t%ds\t%d bytes\n", name, s.Size, s.AgeSeconds, s.Bytes)
		}
		return nil
	}}
	ls.Flags().BoolVar(&asJSON, "json", false, "JSON inventory")
	ls.Flags().StringVar(&host, "host", "", "Read a remote host")
	ls.Flags().StringVar(&config, "config", "", "Dispatch config")
	rm := &cobra.Command{Use: "rm <id>", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, a []string) error { return sbx.DefaultStore().Remove(a[0]) }}
	prune := &cobra.Command{Use: "prune", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		n, e := sbx.DefaultStore().Prune()
		if e == nil {
			fmt.Fprintf(cmd.OutOrStdout(), "pruned %d snapshots\n", n)
		}
		return e
	}}
	// exec is useful for bounded acceptance and administrative tasks. Dispatch
	// uses the same Restore/Run API, with only configured runtime env injected.
	var execRepo, execBase, size, network string
	var timeout time.Duration
	run := &cobra.Command{Use: "exec -- COMMAND [ARG...]", Args: cobra.MinimumNArgs(1), RunE: func(cmd *cobra.Command, a []string) error {
		r := sbx.Defaults()
		r.Size = size
		r.Network = network
		r.IdleTimeout = timeout.String()
		if e := r.Validate(); e != nil {
			return e
		}
		ctx, cancel := context.WithTimeout(cmd.Context(), timeout)
		defer cancel()
		v, lat, e := sbx.DefaultStore().Restore(ctx, execRepo, execBase, "default", r)
		if e != nil {
			return e
		}
		defer v.Close()
		fmt.Fprintf(cmd.ErrOrStderr(), "%s restored in %s\n", v.ID, lat.Round(time.Millisecond))
		out := &sbx.Output{Writer: cmd.OutOrStdout()}
		defer out.Flush()
		result, e := v.Run(ctx, sbx.RunRequest{Argv: a, Env: map[string]string{}, Timeout: int(timeout.Seconds())}, func(b []byte) { out.Write(b) })
		if e != nil {
			return e
		}
		if result.Code != 0 {
			return fmt.Errorf("sandbox: task exited %d", result.Code)
		}
		return nil
	}}
	run.Flags().StringVar(&execRepo, "repo", "", "Warm snapshot owner/repo")
	run.Flags().StringVar(&execBase, "base", "", "Warm snapshot base")
	run.Flags().StringVar(&size, "size", "standard", "Worker size")
	run.Flags().StringVar(&network, "network", "none", "none or egress")
	run.Flags().DurationVar(&timeout, "timeout", 5*time.Minute, "Hard task deadline")
	for _, action := range []string{"push", "pull"} {
		var ref sbx.SnapshotRef
		syncCmd := &cobra.Command{Use: action, Short: action + " an immutable snapshot bundle to/from S3", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			sync, err := sbx.DefaultStore().RemoteSync()
			if err != nil {
				return err
			}
			if cmd.Name() == "push" {
				return sync.Push(cmd.Context(), ref)
			}
			return sync.Pull(cmd.Context(), ref)
		}}
		syncCmd.Flags().StringVar(&ref.Profile, "profile", "default", "Toolchain profile")
		syncCmd.Flags().StringVar(&ref.Size, "size", "standard", "Worker size")
		syncCmd.Flags().StringVar(&ref.Repo, "repo", "", "Warm snapshot owner/repo")
		syncCmd.Flags().StringVar(&ref.Base, "base", "", "Warm snapshot base")
		c.AddCommand(syncCmd)
	}
	c.AddCommand(build, warm, ls, rm, prune, run)
	return c
}
