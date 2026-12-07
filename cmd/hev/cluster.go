package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"text/tabwriter"

	"github.com/hev/kit/internal/cluster"
	"github.com/hev/kit/internal/workspace"
	"github.com/spf13/cobra"
)

const clusterHint = "Cluster is disabled; add [cluster] or [workspaces.<name>.cluster] with bind and key_ref/key_op_ref to ~/.hev/config.toml (or HEV_CONFIG)."

const clusterWorkspaceHelp = `Workspace scoping:
  - Isolated ring ([workspaces.<name>.cluster] with key_op_ref, seeds, network):
    hosts in that workspace join a separate SWIM ring with its own encryption
    key. Running cluster ls or status on a member of that ring reports the
    isolated ring; running from a front-of-house host on another ring reports
    an isolated non-member view without leaking this host's ring.
  - Shared ring ([cluster] without [workspaces.<name>.cluster]):
    cluster ls, owners, and status filter members, counts, rolling windows, and
    counters to hosts allowed by the selected workspace (excluding hosts
    claimed exclusively by other active workspaces). cluster join and leave
    remain refused outside the selected workspace's host boundary.`

func newClusterCommand() *cobra.Command {
	root := newNodesCommand()
	root.Use = "cluster"
	root.Short = "Manage cluster membership and SSH dispatch access"
	root.Hidden = false

	for _, c := range root.Commands() {
		switch c.Name() {
		case "join":
			joinSSH := c.RunE
			c.Use += " | join ADDR:PORT"
			c.Short = "Join with an SSH invitation or an encrypted cluster address"
			c.RunE = func(cmd *cobra.Command, args []string) error {
				// Invite codes are base64url and cannot contain a colon.
				if len(args) == 1 && strings.Contains(args[0], ":") {
					return runClusterCommand(cmd, "join", args[0])
				}
				return joinSSH(cmd, args)
			}
		case "ls":
			listSSH := c.RunE
			var sshOnly bool
			c.Flags().BoolVar(&sshOnly, "ssh", false, "List SSH dispatch access even when encrypted membership is configured")
			c.Short = "List cluster members or SSH dispatch access"
			c.Long = "List cluster members or SSH dispatch access.\n\n" + clusterOwnersHelp + "\n\n" + clusterWorkspaceHelp
			c.RunE = func(cmd *cobra.Command, args []string) error {
				if sshOnly {
					return listSSH(cmd, args)
				}
				selected, err := currentWorkspace()
				if err != nil {
					return err
				}
				cfg, err := cluster.LoadConfig("")
				if err != nil {
					return err
				}
				if selected.Cluster.Configured() && (cfg == nil || cfg.Workspace != selected.Name) {
					return emitClusterMembers(cmd, []cluster.Member{})
				}
				if cfg == nil {
					return listSSH(cmd, args)
				}
				return queryCluster(cmd, "ls", "", selected, cfg)
			}
		}
	}

	owners := &cobra.Command{Use: "owners", Short: "Total open runs and orchestrators per owner across members", Long: "Total each owner's open runs and live orchestrators across cluster members, from local hevd only (no SSH).\n\n" + clusterOwnersHelp, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return runClusterCommand(cmd, "owners", "")
	}}
	owners.Flags().Bool("json", false, "Print JSON")
	root.AddCommand(owners)
	status := &cobra.Command{Use: "status", Short: "Show encrypted hevd membership and usage status", Long: "Show encrypted hevd membership and usage status.\n\n" + clusterWorkspaceHelp, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		return runClusterCommand(cmd, "status", "")
	}}
	status.Flags().Bool("json", false, "Print JSON")
	root.AddCommand(status,
		&cobra.Command{Use: "leave", Short: "Leave encrypted hevd membership", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			return runClusterCommand(cmd, "leave", "")
		}},
		newHygieneCommand(),
	)
	return root
}

func runClusterCommand(cmd *cobra.Command, action, address string) error {
	selected, err := currentWorkspace()
	if err != nil {
		return err
	}
	readOnly := action == "status" || action == "owners"
	if !readOnly {
		if err := selected.RequireHost(selfHostLabel()); err != nil {
			return err
		}
	}
	cfg, err := cluster.LoadConfig("")
	if err != nil {
		return err
	}
	if readOnly && selected.Cluster.Configured() && (cfg == nil || cfg.Workspace != selected.Name) {
		asJSON, _ := cmd.Flags().GetBool("json")
		if action == "owners" {
			totals := []clusterOwnerTotal{}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(totals)
			}
			return printClusterOwners(cmd.OutOrStdout(), totals)
		}
		st := cluster.IsolatedRemoteStatus(selected.Name, selected.Cluster.Network)
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(st)
		}
		return printClusterStatus(cmd.OutOrStdout(), &st)
	}
	if cfg == nil {
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		fmt.Fprintln(cmd.OutOrStdout(), clusterHint)
		return errors.New("cluster disabled")
	}
	if !readOnly && cfg.Workspace != "" && cfg.Workspace != selected.Name {
		return fmt.Errorf("workspace boundary: host %q cluster belongs to workspace %q", selfHostLabel(), cfg.Workspace)
	}
	return queryCluster(cmd, action, address, selected, cfg)
}

// clusterOwnersHelp documents the owner fields hev/shell reads.
const clusterOwnersHelp = `Each member in --json carries what reports to whom on it:

  "owners": [{"owner": "macbook/foh-kit-15", "runs": 2, "orchestrators": 1}],
  "owners_at": "2026-11-29T15:20:00Z",
  "owners_stale": false

owner is the HOST/SESSION a reply resolves to (a bare session is on the
machine that sent the order); runs counts open runs executing on that member
(running, halting, queued, blocked, needs-review) and orchestrators its live
orchestrators. Work with no reply is left out. owners is absent when the
member has sent no summary (an older build) and [] when nothing is open.
Members refresh every 20s; owners_stale is true past 2m, and the counts are
still shown. "owners_truncated": true means the member kept its largest 64
owners.`

func emitClusterMembers(cmd *cobra.Command, members []cluster.Member) error {
	if members == nil {
		members = []cluster.Member{}
	}
	asJSON, _ := cmd.Flags().GetBool("json")
	if asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(members)
	}
	return printClusterMembers(cmd.OutOrStdout(), members)
}

func queryCluster(cmd *cobra.Command, action, address string, selected workspace.Selection, cfg *cluster.Config) error {
	wire := action
	if action == "owners" {
		wire = "ls"
	}
	local := selfHostLabel()
	foreignIsolated := cfg != nil && cfg.Workspace != "" && cfg.Workspace != selected.Name
	ownIsolated := cfg != nil && cfg.Workspace == selected.Name && selected.Cluster.Configured()

	r, err := cluster.Query(cmd.Context(), cluster.Request{Action: wire, Address: address})
	if err != nil {
		return err
	}
	if r.Status != nil && r.Status.Workspace != "" && r.Status.Workspace != selected.Name {
		foreignIsolated = true
	}
	asJSON, _ := cmd.Flags().GetBool("json")
	switch action {
	case "ls", "owners":
		if foreignIsolated {
			r.Members = []cluster.Member{}
		} else if !ownIsolated {
			r.Members = slices.DeleteFunc(r.Members, func(member cluster.Member) bool {
				return !selected.AllowsHost(member.Name) && !(member.Self && selected.AllowsHost(local))
			})
		}
		if r.Members == nil {
			r.Members = []cluster.Member{}
		}
		if action == "owners" {
			totals := clusterOwnerTotals(r.Members)
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(totals)
			}
			return printClusterOwners(cmd.OutOrStdout(), totals)
		}
		return emitClusterMembers(cmd, r.Members)
	case "status":
		st := *r.Status
		if foreignIsolated {
			st = cluster.FilterStatus(st, r.Members, func(string) bool { return false }, false)
			st.Workspace = selected.Name
			st.Network = ""
			st.Scope = "filtered"
		} else if ownIsolated {
			if st.Workspace == "" {
				st.Workspace = selected.Name
			}
			if st.Network == "" {
				st.Network = selected.Cluster.Network
			}
			st.Scope = "isolated"
		} else if selected.HasHostScope() {
			st = cluster.FilterStatus(st, r.Members, selected.AllowsHost, selected.AllowsHost(local))
			st.Workspace = selected.Name
			st.Scope = "filtered"
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(&st)
		}
		return printClusterStatus(cmd.OutOrStdout(), &st)
	default:
		fmt.Fprintln(cmd.OutOrStdout(), "cluster "+action+": ok")
		return nil
	}
}
func printClusterMembers(out io.Writer, members []cluster.Member) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tSTATE\tADDRESS\tVERSION/CHANNEL\tOS/ARCH\tDISPATCH/CAP\tACTIVITY\tCHANGED")
	for _, m := range members {
		name := m.Name
		if m.Self {
			name += "*"
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s/%s\t%s/%s\t%t/%d\t%s\t%s ago\n", name, m.State, m.Address, m.Version, m.Channel, m.OS, m.Arch, m.Dispatch, m.Cap, m.Activity.Short(), m.Since)
	}
	return w.Flush()
}

// clusterOwnerTotal is one owner's counts summed across members.
type clusterOwnerTotal struct {
	cluster.OwnerCount
	// Members names the members the counts came from; Stale lists those
	// whose summary is stale.
	Members []string `json:"members"`
	Stale   []string `json:"stale,omitempty"`
}

func clusterOwnerTotals(members []cluster.Member) []clusterOwnerTotal {
	byOwner := map[string]*clusterOwnerTotal{}
	for _, m := range members {
		stale := m.OwnersStale != nil && *m.OwnersStale
		for _, o := range m.Owners {
			t := byOwner[o.Owner]
			if t == nil {
				t = &clusterOwnerTotal{OwnerCount: cluster.OwnerCount{Owner: o.Owner}, Members: []string{}}
				byOwner[o.Owner] = t
			}
			t.Runs += o.Runs
			t.Orchestrators += o.Orchestrators
			t.Members = append(t.Members, m.Name)
			if stale {
				t.Stale = append(t.Stale, m.Name)
			}
		}
	}
	out := make([]clusterOwnerTotal, 0, len(byOwner))
	for _, t := range byOwner {
		out = append(out, *t)
	}
	slices.SortFunc(out, func(a, b clusterOwnerTotal) int { return strings.Compare(a.Owner, b.Owner) })
	return out
}

func printClusterOwners(out io.Writer, totals []clusterOwnerTotal) error {
	w := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	fmt.Fprintln(w, "OWNER\tRUNS\tORCHESTRATORS\tMEMBERS")
	for _, t := range totals {
		on := strings.Join(t.Members, ",")
		if len(t.Stale) > 0 {
			on += " (stale: " + strings.Join(t.Stale, ",") + ")"
		}
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\n", t.Owner, t.Runs, t.Orchestrators, on)
	}
	return w.Flush()
}
func printClusterStatus(out io.Writer, s *cluster.Status) error {
	if s.Self != "" {
		fmt.Fprintf(out, "Self: %s\n", s.Self)
	}
	if s.Workspace != "" || s.Scope != "" || s.Network != "" {
		var details []string
		if s.Scope != "" {
			details = append(details, s.Scope)
		}
		if s.Network != "" {
			details = append(details, "network: "+s.Network)
		}
		if len(details) > 0 {
			fmt.Fprintf(out, "Workspace: %s (%s)\n", s.Workspace, strings.Join(details, "; "))
		} else {
			fmt.Fprintf(out, "Workspace: %s\n", s.Workspace)
		}
	}
	fmt.Fprintf(out, "Enabled: %t; running: %t; key loaded: %t\nBound: %s\nMembers: %v\nSeed state: %s; next retry: %s\nKey retry: %s\n", s.Enabled, s.Running, s.KeyLoaded, s.Bound, s.Counts, s.SeedState, s.SeedRetry, s.KeyRetry)
	if s.Error != "" {
		fmt.Fprintln(out, s.Error)
	}
	rolling, _ := json.Marshal(s.Rolling)
	fmt.Fprintf(out, "Rolling hour/day per node: %s\nCounters: %s\n", rolling, s.Counters)
	return nil
}
func init() { rootCmd.AddCommand(newClusterCommand()) }
