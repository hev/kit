package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/filearchive"
	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/internal/publictrace"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/internal/workspace"
	"github.com/spf13/cobra"
)

func publicTraceConfig() (string, string, publictrace.Author, error) {
	var cfg struct {
		Kit struct {
			Key, API, Service, Author string
			AuthorName                string `toml:"author_name"`
		} `toml:"kit"`
	}
	if _, e := toml.DecodeFile(layerenv.ConfigPath(), &cfg); e != nil && !errors.Is(e, os.ErrNotExist) {
		return "", "", publictrace.Author{}, fmt.Errorf("could not read public trace configuration")
	}
	key := cfg.Kit.Key
	if v, ok := os.LookupEnv("HEV_API_KEY"); ok {
		key = v
	}
	base := cfg.Kit.API
	if base == "" {
		base = cfg.Kit.Service
	}
	if v := os.Getenv("HEV_KIT_SERVICE"); v != "" {
		base = v
	}
	if base == "" {
		base = "https://kit.hevmind.com"
	}
	name := cfg.Kit.AuthorName
	if name == "" {
		name = cfg.Kit.Author
	}
	return base, key, publictrace.Author{Handle: publictrace.AuthorHandle(name), Name: name}, nil
}

func newTracesPublishCmd() *cobra.Command {
	var tree, context, images, dry, asJSON bool
	var title, note, author, out, namespace, orderFile, reportFile string
	c := &cobra.Command{Use: "publish <id...>", Short: "Publish a scrubbed public trace snapshot", Args: cobra.MinimumNArgs(1)}
	c.RunE = func(cmd *cobra.Command, args []string) error {
		var store traceStore
		var e error
		if dry {
			store, e = publicTraceLocalArchive(namespace)
		} else {
			store, e = traces(namespace)
		}
		if e != nil {
			return e
		}
		rows, e := store.ListSessionRows(-1, nil)
		if e != nil {
			return e
		}
		selected := []trace.SessionRow{}
		seen := map[string]bool{}
		for _, arg := range args {
			var matches []trace.SessionRow
			for _, r := range rows {
				if strings.HasPrefix(r.SessionID, arg) || tree && r.TraceID == arg {
					matches = append(matches, r)
				}
			}
			if len(matches) == 0 {
				if dry {
					return fmt.Errorf("offline dry-run: no local trace matching %q", arg)
				}
				return fmt.Errorf("no trace matching %q", arg)
			}
			if len(matches) > 1 && !(tree && matches[0].TraceID == arg) {
				return fmt.Errorf("ambiguous trace %q", arg)
			}
			if tree {
				tid := matches[0].TraceID
				if tid == "" {
					return fmt.Errorf("session has no trace_id")
				}
				matches = nil
				for _, r := range rows {
					if r.TraceID == tid {
						matches = append(matches, r)
					}
				}
				sort.SliceStable(matches, func(i, j int) bool {
					if matches[i].Start == matches[j].Start {
						return matches[i].SessionID < matches[j].SessionID
					}
					return matches[i].Start < matches[j].Start
				})
			}
			for _, r := range matches {
				if !seen[r.SessionID] {
					seen[r.SessionID] = true
					selected = append(selected, r)
				}
			}
		}
		inputs := []publictrace.Input{}
		for _, r := range selected {
			blocks, e := store.ListBlockRows(r.SessionID)
			if e != nil {
				return e
			}
			turns := publicTurns(blocks)
			captured, captureErr := sessionTurns(store, r.SessionID)
			if captureErr == nil {
				turns = blockTurns(store, captured)
			} else if len(blocks) == 0 {
				return captureErr
			}
			inputs = append(inputs, publictrace.Input{Row: r, Turns: turns})
		}
		// Agent relationships are recorded on blocks. Resolve them only within
		// the selection; never expose the private agent identifiers.
		agents := map[string]string{}
		for _, in := range inputs {
			for _, t := range in.Turns {
				if t.AgentID != "" {
					agents[t.AgentID] = in.Row.SessionID
				}
			}
		}
		for i := range inputs {
			for _, t := range inputs[i].Turns {
				if p := agents[t.ParentAgentID]; p != "" && p != inputs[i].Row.SessionID {
					inputs[i].ParentID = p
					break
				}
			}
		}
		if tree {
			spans, err := defaultStatsRuntime().Spans(store, 0)
			if err != nil {
				return err
			}
			bySpan := map[string]trace.SpanRow{}
			spanSession := map[string]string{}
			for _, sp := range spans {
				bySpan[sp.ID] = sp
				if sp.SessionID != "" {
					spanSession[sp.ID] = sp.SessionID
				}
			}
			for i := range inputs {
				if inputs[i].ParentID != "" {
					continue
				}
				p := inputs[i].Row.ParentSpanID
				visited := map[string]bool{}
				for p != "" && !visited[p] {
					visited[p] = true
					sp := bySpan[p]
					if id := spanSession[p]; id != "" && id != inputs[i].Row.SessionID && seen[id] {
						inputs[i].ParentID = id
						break
					}
					if sp.Caller != "" {
						var caller struct {
							Session        string `json:"session"`
							HarnessSession string `json:"harness_session"`
						}
						if json.Unmarshal([]byte(sp.Caller), &caller) == nil {
							for _, id := range []string{caller.HarnessSession, caller.Session} {
								if seen[id] && id != inputs[i].Row.SessionID {
									inputs[i].ParentID = id
									break
								}
							}
						}
					}
					if inputs[i].ParentID != "" {
						break
					}
					p = sp.ParentSpanID
				}
			}
		}
		base, key, identity, e := publicTraceConfig()
		if e != nil {
			return e
		}
		var client *publictrace.Client
		if author != "" {
			identity = publictrace.Author{Handle: publictrace.AuthorHandle(author), Name: author}
		}
		if !dry {
			client, e = publictrace.NewClient(base, key)
			if e != nil {
				return e
			}
			if author == "" {
				identity, e = client.Identity(cmd.Context())
				if e != nil {
					return e
				}
			}
		} else if identity.Handle == "" {
			identity = publictrace.Author{Handle: "anonymous", Name: "anonymous"}
		}
		kind := "session"
		if tree {
			kind = "tree"
		}
		if len(args) > 1 {
			kind = "bundle"
		}
		var order, report string
		for _, attachment := range []struct {
			path   string
			target *string
		}{{orderFile, &order}, {reportFile, &report}} {
			if attachment.path == "" {
				continue
			}
			data, err := os.ReadFile(attachment.path)
			if err != nil {
				return fmt.Errorf("read public trace attachment: %w", err)
			}
			*attachment.target = string(data)
		}
		snap, e := publictrace.Build(inputs, publictrace.Options{Order: order, Report: report, Kind: kind, Title: title, Note: note, Author: identity, IncludeContext: context, IncludeImages: images})
		if e != nil {
			return e
		}
		data, e := json.MarshalIndent(snap, "", "  ")
		if e != nil {
			return e
		}
		if out != "" {
			if e = os.WriteFile(out, append(data, '\n'), 0600); e != nil {
				return e
			}
		}
		turns := 0
		for _, s := range snap.Sessions {
			turns += len(s.Turns)
		}
		if dry {
			summary := struct {
				Kind      string                `json:"kind"`
				Sessions  int                   `json:"sessions"`
				Turns     int                   `json:"turns"`
				Bytes     int                   `json:"bytes"`
				Redaction publictrace.Redaction `json:"redaction"`
				Stripped  []string              `json:"stripped_fields"`
			}{snap.Kind, len(snap.Sessions), turns, len(data), snap.Redaction, []string{"host", "source_path", "workdir", "instance", "session_id"}}
			if !context {
				summary.Stripped = append(summary.Stripped, "start_context")
			}
			if !images {
				summary.Stripped = append(summary.Stripped, "images")
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(summary)
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%s: %d sessions, %d turns, %d bytes\nredactions: %v\nstripped: %s\n", summary.Kind, summary.Sessions, summary.Turns, summary.Bytes, summary.Redaction.Counts, strings.Join(summary.Stripped, ", "))
			return nil
		}
		result, e := client.Publish(cmd.Context(), snap, true)
		if e != nil {
			return e
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
		}
		fmt.Fprintln(cmd.OutOrStdout(), result.URL)
		return nil
	}
	f := c.Flags()
	f.BoolVar(&tree, "tree", false, "Include every session sharing the trace ID")
	f.StringVar(&title, "title", "", "Public title")
	f.StringVar(&note, "note", "", "Public note")
	f.StringVar(&author, "author", "", "Public author handle")
	f.BoolVar(&context, "include-context", false, "Include scrubbed start context")
	f.BoolVar(&images, "include-images", false, "Include scrubbed image metadata")
	f.BoolVar(&dry, "dry-run", false, "Build locally without network calls")
	f.StringVar(&orderFile, "order-file", "", "Attach an order file (scrubbed and size-capped)")
	f.StringVar(&reportFile, "report-file", "", "Attach a report file (scrubbed and size-capped)")
	f.StringVar(&out, "out", "", "Write snapshot JSON")
	f.BoolVar(&asJSON, "json", false, "Print JSON result")
	f.StringVar(&namespace, "namespace", "", "Trace namespace")
	return c
}
func publicTurns(rows []trace.BlockRow) []trace.Turn {
	sort.SliceStable(rows, func(i, j int) bool {
		if rows[i].Seq == rows[j].Seq {
			return rows[i].Part < rows[j].Part
		}
		return rows[i].Seq < rows[j].Seq
	})
	var turns []trace.Turn
	byID := map[string]int{}
	for _, r := range rows {
		key := r.TurnUUID
		if key == "" {
			key = fmt.Sprint(r.Seq)
		}
		i, ok := byID[key]
		if !ok {
			i = len(turns)
			byID[key] = i
			turns = append(turns, trace.Turn{Seq: r.Seq, TS: time.UnixMilli(r.Start).UTC().Format(time.RFC3339), Role: r.Role, Model: r.Model, Effort: r.Effort, AgentID: r.AgentID, ParentAgentID: r.ParentAgentID})
		}
		b := trace.Block{Type: r.BlockType, Text: r.Text, ToolName: r.ToolName, ToolUseID: r.ToolUseID, IsError: r.Resulted && !r.OK, ResultBytes: r.ResultBytes, Images: r.Images}
		if r.ExitCode != nil {
			x := int(*r.ExitCode)
			b.ExitCode = &x
		}
		turns[i].Blocks = append(turns[i].Blocks, b)
	}
	return turns
}
func newTracesUnpublishCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{Use: "unpublish <public-id>", Short: "Remove a published trace", Args: cobra.ExactArgs(1), RunE: func(cmd *cobra.Command, args []string) error {
		base, key, _, e := publicTraceConfig()
		if e != nil {
			return e
		}
		client, e := publictrace.NewClient(base, key)
		if e != nil {
			return e
		}
		if e = client.Unpublish(cmd.Context(), args[0]); e != nil {
			return e
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]string{"id": args[0], "status": "unpublished"})
		}
		fmt.Fprintln(cmd.OutOrStdout(), "Unpublished", args[0])
		return nil
	}}
	c.Flags().BoolVar(&asJSON, "json", false, "Print JSON result")
	return c
}
func newTracesPublicCmd() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{Use: "public", Short: "Manage public traces"}
	ls := &cobra.Command{Use: "ls", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
		base, key, _, e := publicTraceConfig()
		if e != nil {
			return e
		}
		client, e := publictrace.NewClient(base, key)
		if e != nil {
			return e
		}
		rows, e := client.List(cmd.Context())
		if e != nil {
			return e
		}
		if asJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(map[string]any{"traces": rows})
		}
		for _, r := range rows {
			fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\n", r.ID, r.Title, r.URL)
		}
		return nil
	}}
	ls.Flags().BoolVar(&asJSON, "json", false, "Print JSON result")
	c.AddCommand(ls)
	return c
}

// publicTraceLocalArchive deliberately avoids opening a hosted target or resolving
// its credentials. Dry runs use only the local archive, even on hosted installs.
func publicTraceLocalArchive(namespace string) (traceStore, error) {
	w, err := currentWorkspace()
	if err != nil {
		return nil, err
	}
	if w.IsolatedStorage() {
		traces, _ := w.Namespaces()
		if namespace != "" && namespace != traces {
			return nil, fmt.Errorf("workspace boundary: namespace %q is outside workspace %q", namespace, w.Name)
		}
		dir := w.TraceSettings().ArchiveDir
		if dir == "~" || strings.HasPrefix(dir, "~/") || strings.HasPrefix(dir, `~\`) {
			home, err := os.UserHomeDir()
			if err != nil {
				return nil, err
			}
			if dir == "~" {
				dir = home
			} else {
				dir = filepath.Join(home, dir[2:])
			}
		}
		if dir == "" {
			dir = filepath.Join(w.Root(), "archive")
		}
		return filearchive.OpenLazy(dir, traces)
	}
	cfg, err := daemon.LoadConfig()
	if err != nil {
		return nil, err
	}
	if namespace == "" {
		namespace = cfg.LayerNamespace
	}
	definitions, err := workspace.Read(workspace.ConfigPath())
	if err != nil {
		return nil, err
	}
	if err := definitions.CheckNamespace(w.Name, namespace); err != nil {
		return nil, err
	}
	return filearchive.OpenLazy(filearchive.Root(cfg.ArchiveDir), namespace)
}
