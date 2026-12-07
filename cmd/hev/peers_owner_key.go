package main

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/hevdnet"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

// newPeersOwnerKeyCommand is `hev peers owner-key`, run on a target host by
// its operator: it issues, rotates and revokes the owner keys this host's
// hevd accepts for owner-authority dispatch and orchestrator operations.
// Only each key's SHA-256 is kept (~/.hev/hevd/owner-keys.json, 0600); a
// token is written once, to a new 0600 file or a pipe, never a terminal.
func newPeersOwnerKeyCommand() *cobra.Command {
	root := &cobra.Command{Use: "owner-key", Short: "Issue, rotate and revoke this host's hevd owner keys", Long: `An owner key lets a caller send this host's owner-authority operations
(dispatch validate, rework, amend, adopt, say --resolve, orchestrate apply,
say, wake, stop, retire, follow) over hevd instead of SSH. It carries the same
authority as the owner's own SSH key, so issue one only to your own machines.

  hev peers owner-key issue LABEL --out - | ssh CALLER hev peers hosts set HOST --owner-file -
  hev peers owner-key rotate LABEL --out FILE   # old key refused at once
  hev peers owner-key revoke LABEL              # refused at once
  hev peers owner-key ls

This host keeps only each key's SHA-256. Nothing here prints a key to a
terminal, a log or an error.`, SilenceUsage: true}
	for _, verb := range []string{"issue", "rotate"} {
		verb := verb
		var out string
		short := "Issue an owner key for a caller LABEL (e.g. laptop)"
		if verb == "rotate" {
			short = "Replace LABEL's owner key; the old one is refused immediately"
		}
		c := &cobra.Command{Use: verb + " LABEL", Short: short, Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
			w, closeOut, err := ownerKeyOutput(cmd, out)
			if err != nil {
				return err
			}
			mint := hevdnet.IssueOwnerKey
			if verb == "rotate" {
				mint = hevdnet.RotateOwnerKey
			}
			token, err := mint("", args[0])
			if err != nil {
				closeOut(false)
				return err
			}
			_, err = fmt.Fprintln(w, token)
			if cerr := closeOut(err == nil); err == nil {
				err = cerr
			}
			if err != nil {
				return fmt.Errorf("owner key %s was %sd but could not be written out; rotate it", args[0], verb)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "%sd owner key %s\n", verb, args[0])
			return nil
		}}
		c.Flags().StringVar(&out, "out", "", "Write the key to FILE (0600, must not exist) or - for stdout (not a terminal)")
		root.AddCommand(c)
	}
	root.AddCommand(&cobra.Command{Use: "revoke LABEL", Short: "Revoke LABEL's owner key immediately", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		if err := hevdnet.RevokeOwnerKey("", args[0]); err != nil {
			return err
		}
		fmt.Fprintf(cmd.OutOrStdout(), "revoked owner key %s\n", args[0])
		return nil
	}})
	var asJSON bool
	ls := &cobra.Command{Use: "ls", Aliases: []string{"list"}, Short: "List owner key labels (never keys or hashes)", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		keys, err := hevdnet.ListOwnerKeys("")
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(keys)
		}
		for _, k := range keys {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\tcreated %s\n", k.Label, k.Created.Format(time.RFC3339))
		}
		return nil
	}}
	ls.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	root.AddCommand(ls)
	return root
}

// ownerKeyOutput opens where a new key goes before it is minted, so a
// refused destination mints nothing. closeOut(false) removes a file that
// never received the key.
func ownerKeyOutput(cmd *cobra.Command, out string) (io.Writer, func(bool) error, error) {
	switch out {
	case "":
		return nil, nil, fmt.Errorf("--out FILE or --out - is required")
	case "-":
		if f, ok := cmd.OutOrStdout().(*os.File); ok && term.IsTerminal(int(f.Fd())) {
			return nil, nil, fmt.Errorf("refusing to print an owner key to a terminal; pipe it or use --out FILE")
		}
		return cmd.OutOrStdout(), func(bool) error { return nil }, nil
	}
	f, err := os.OpenFile(out, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return nil, nil, fmt.Errorf("%s exists; refusing to overwrite a key file", filepath.Base(out))
		}
		return nil, nil, fmt.Errorf("cannot create %s", filepath.Base(out))
	}
	return f, func(ok bool) error {
		err := f.Close()
		if !ok {
			_ = os.Remove(out)
		}
		return err
	}, nil
}
