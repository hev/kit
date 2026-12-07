package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/hevdnet"
	"github.com/spf13/cobra"
)

// newPeersHostsCommand is `hev peers hosts`: the supported way to configure
// the [peers.hosts] endpoints that make a host hevd-first. Endpoints live in
// one 0600 file per host beside ~/.hev/config.toml (peers-hosts/NAME.toml);
// nothing here prints a token, a grant credential or an owner key.
func newPeersHostsCommand() *cobra.Command {
	root := &cobra.Command{Use: "hosts", Short: "Configure hevd endpoints for other hosts ([peers.hosts])", SilenceUsage: true}
	var asJSON bool
	ls := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "List endpoints (never their secrets)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		hosts, err := hevdnet.ListHosts("")
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(hosts)
		}
		for _, h := range hosts {
			grant := "reads only"
			switch {
			case h.Owner && h.Grant:
				grant = "owner+grant"
			case h.Owner:
				grant = "owner"
			case h.Grant:
				grant = "grant"
			}
			line := fmt.Sprintf("%s\t%s\t%s\t%s", h.Name, h.URL, h.Source, grant)
			if h.Error != "" {
				line += "\tINVALID: " + h.Error
			}
			fmt.Fprintln(cmd.OutOrStdout(), line)
		}
		return nil
	}}
	ls.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	var url, tokenFile, grantFile, ownerFile string
	var clearOwner bool
	set := &cobra.Command{Use: "set NAME", Short: "Add or update an endpoint", Long: `Add or update the hevd endpoint for host NAME (its dispatch SSH alias or
endpoint name, or its peers host label).

  --url        the target's hevd listener, e.g. http://oven.tailnet:7790
  --token-file the target's [peers] token (file, or - for stdin)
  --grant-file a grant credential from ` + "`hev nodes hevd-token`" + ` on the target
               (file, or - for stdin); without one the endpoint serves reads,
               peer sends and inventory, and dispatch mutations stay on SSH
  --owner-file an owner key from ` + "`hev peers owner-key issue`" + ` on the target
               (file, or - for stdin); owner-authority dispatch and
               orchestrator mutations (validate, rework, amend, adopt,
               resolve, orchestrate apply/say/wake/stop/retire) then go over
               hevd, never SSH
  --clear-owner drop the owner key; those operations go back to SSH

Fields not given keep their value, so the token, grant and owner key can be
set in separate calls. No value is ever printed. The file is written atomically with mode 0600.`, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		stdin := 0
		for _, f := range []string{tokenFile, grantFile, ownerFile} {
			if f == "-" {
				stdin++
			}
		}
		if stdin > 1 {
			return errors.New("only one of --token-file, --grant-file and --owner-file may read stdin")
		}
		ep := hevdnet.Endpoint{URL: url}
		var err error
		if ep.Token, err = readSecretArg(cmd.InOrStdin(), tokenFile); err != nil {
			return fmt.Errorf("--token-file: %w", err)
		}
		if ep.Grant, err = readSecretArg(cmd.InOrStdin(), grantFile); err != nil {
			return fmt.Errorf("--grant-file: %w", err)
		}
		if ep.Owner, err = readSecretArg(cmd.InOrStdin(), ownerFile); err != nil {
			return fmt.Errorf("--owner-file: %w", err)
		}
		cur, err := hevdnet.UpdateHost("", args[0], ep, clearOwner)
		if err != nil {
			return err
		}
		mode := "reads, peer sends and inventory"
		if cur.Grant != "" {
			mode += ", dispatch mutations as the grant"
		}
		if cur.Owner != "" {
			mode += ", owner-authority dispatch and orchestrator mutations"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s: %s (%s)\n", args[0], cur.URL, mode)
		return nil
	}}
	set.Flags().StringVar(&url, "url", "", "hevd listener URL")
	set.Flags().StringVar(&tokenFile, "token-file", "", "File holding the target's peers token, or - for stdin")
	set.Flags().StringVar(&grantFile, "grant-file", "", "File holding a grant credential, or - for stdin")
	set.Flags().StringVar(&ownerFile, "owner-file", "", "File holding an owner key, or - for stdin")
	set.Flags().BoolVar(&clearOwner, "clear-owner", false, "Remove the owner key (owner operations go back to SSH)")
	rm := &cobra.Command{Use: "rm NAME", Aliases: []string{"remove"}, Short: "Remove an endpoint file (the host goes back to SSH)", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		return hevdnet.RemoveHost("", args[0])
	}}
	check := &cobra.Command{Use: "check [NAME...]", Short: "Probe endpoints over hevd only (never SSH), in parallel", Args: cobra.ArbitraryArgs, RunE: func(cmd *cobra.Command, args []string) error {
		cfg, err := hevdnet.LoadNetworkConfig("")
		if err != nil {
			return err
		}
		if len(args) == 0 {
			for name := range cfg.Hosts {
				args = append(args, name)
			}
		}
		results := checkEndpoints(cmd.Context(), cfg, args)
		failed := false
		for _, r := range results {
			if asJSON {
				continue
			}
			status := "ok"
			if r.Error != "" {
				status, failed = "FAIL: "+r.Error, true
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s\tinventory %s\tgrant %s\towner %s\t%dms\n", r.Name, status, r.Grant, r.Owner, r.ElapsedMS)
			if r.GrantError != "" || r.OwnerError != "" {
				failed = true
			}
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(results)
		}
		if failed {
			return &commandExit{1}
		}
		return nil
	}}
	check.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	root.AddCommand(ls, set, rm, check)
	return root
}

type endpointCheck struct {
	Name       string `json:"name"`
	Error      string `json:"error,omitempty"`
	Grant      string `json:"grant"`
	GrantError string `json:"grant_error,omitempty"`
	Owner      string `json:"owner"`
	OwnerError string `json:"owner_error,omitempty"`
	ElapsedMS  int64  `json:"elapsed_ms"`
}

// checkEndpoints probes each endpoint's inventory and, when it has one, its
// grant (a read-only admission-ls as the grant). Every probe is one bounded
// hevd request; hosts run in parallel.
func checkEndpoints(ctx context.Context, cfg hevdnet.NetworkConfig, names []string) []endpointCheck {
	out := make([]endpointCheck, len(names))
	var wg sync.WaitGroup
	for i, name := range names {
		wg.Add(1)
		go func(i int, name string) {
			defer wg.Done()
			start := time.Now()
			r := endpointCheck{Name: name, Grant: "none", Owner: "none"}
			defer func() { r.ElapsedMS = time.Since(start).Milliseconds(); out[i] = r }()
			ep, ok := cfg.Hosts[name]
			if !ok {
				r.Error = "no endpoint configured"
				return
			}
			if err := ep.Validate(); err != nil {
				r.Error = err.Error()
				return
			}
			var raw json.RawMessage
			if err := hevdnet.PostJSON(ctx, nil, name, ep, "/v1/peers/inventory", map[string]any{"label": name}, &raw, hevdnet.MaxWire); err != nil {
				r.Error = err.Error()
			}
			if ep.Owner != "" {
				// A read-only owner action proves the key without changing anything.
				var resp dispatch.Response
				err := hevdnet.PostJSONWith(ctx, nil, name, ep, dispatch.HEVDRPCPath, map[string]string{dispatch.HEVDOwnerHeader: ep.Owner}, dispatch.Request{Action: "admission-ls"}, &resp, hevdnet.MaxResponse)
				switch {
				case err != nil:
					r.Owner, r.OwnerError = "FAIL", err.Error()
				case resp.Error != "" && !strings.Contains(resp.Error, "permission denied"):
					r.Owner, r.OwnerError = "FAIL", resp.Error
				default:
					r.Owner = "ok"
				}
			}
			if ep.Grant == "" {
				return
			}
			var resp dispatch.Response
			err := hevdnet.PostJSONWith(ctx, nil, name, ep, dispatch.HEVDRPCPath, map[string]string{dispatch.HEVDGrantHeader: ep.Grant}, dispatch.HEVDGrantBody{Action: "admission-ls"}, &resp, hevdnet.MaxResponse)
			switch {
			case err != nil:
				r.Grant, r.GrantError = "FAIL", err.Error()
			case resp.Error != "" && !strings.Contains(resp.Error, "permission denied"):
				r.Grant, r.GrantError = "FAIL", resp.Error
			default:
				r.Grant = "ok"
			}
		}(i, name)
	}
	wg.Wait()
	return out
}

// readSecretArg reads a one-line secret from a file or stdin ("-"). The
// value is never echoed.
func readSecretArg(stdin io.Reader, path string) (string, error) {
	if path == "" {
		return "", nil
	}
	var b []byte
	var err error
	if path == "-" {
		b, err = io.ReadAll(io.LimitReader(stdin, 4096))
	} else {
		b, err = os.ReadFile(path)
	}
	if err != nil {
		return "", errors.New("unreadable")
	}
	v := strings.TrimSpace(string(b))
	if v == "" || strings.ContainsAny(v, " \t\r\n") {
		return "", errors.New("expected one value on one line")
	}
	return v, nil
}
