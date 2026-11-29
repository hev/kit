package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/hev/kit/internal/weave"
	"github.com/spf13/cobra"
)

func init() { rootCmd.AddCommand(newContextCommand()) }

// newContextCommand is Weave's CLI inside hev. Each subcommand hands its
// arguments to the ported implementation unchanged, so flags, errors and
// output match `weave COMMAND`. review also accepts --run NAME [--attempt N]
// to open the bundle a dispatch run on this host was given.
func newContextCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "context",
		Short: "Compose explicit agent context from a recipe",
		Long: `Compose explicit, reproducible agent context (ported from Weave).

  hev context plan    ORDER.md --root REPO --out NEW   inventory and starting recipe for an order
  hev context assess  --root DIR --out NEW         find instructions and skills, report findings
  hev context extract --root DIR --out NEW         assess, and copy the sources into NEW/sources
  hev context build   --root DIR --recipe R.json --out NEW
  hev context diff    --before A --after B --out NEW
  hev context review  --bundle DIR [--addr 127.0.0.1:0]
  hev context review  --run NAME [--attempt N]     the bundle a dispatch run on this host was given
  hev context show    DIGEST [--json]              an archived dispatch context (full digest or 8+ hex prefix)
  hev context export  DIGEST --out NEW             materialize an archived context as a bundle directory

A recipe is JSON with a version, a task and an ordered list of sources:
{"version":1,"task":"...","sources":[{"path":"AGENTS.md","target":"AGENTS.md"}]}.
A Markdown source may keep or drop sections by heading:
{"path":"AGENTS.md","target":"AGENTS.md","drop":["## Release process"]}.
Outputs must be new directories. review binds loopback addresses only.
Name a recipe with "context: PATH" in an order's frontmatter and dispatch
builds the bundle at launch and gives it to the worker, or pass a local recipe
for one dispatch with hev dispatch ORDER.md --context-file R.json; see
https://hevkit.com/docs/context. Every context a dispatch launches with is
archived by digest under ~/.hev/contexts ($HEV_CONTEXT_ARCHIVE_DIR), and
mirrored to Layer when the workspace has a Layer key; replay one with
hev dispatch replay DIGEST.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}
	for _, name := range []string{"assess", "extract", "build", "diff", "review"} {
		name := name
		c.AddCommand(&cobra.Command{
			Use:                name + " [flags]",
			Short:              contextShort[name],
			DisableFlagParsing: true,
			SilenceUsage:       true,
			RunE: func(cmd *cobra.Command, args []string) error {
				if name == "review" {
					var err error
					if args, err = reviewRunArgs(args); err != nil {
						return err
					}
				}
				return weave.Run(append([]string{name}, args...), cmd.OutOrStdout())
			},
		})
	}
	c.AddCommand(newContextPlanCommand(), newContextShowCommand(), newContextExportCommand())
	return c
}

// newContextPlanCommand proposes a starting recipe for an order: everything
// the assessment finds, whole, with sizes, sections and findings attached.
func newContextPlanCommand() *cobra.Command {
	var root, out string
	c := &cobra.Command{
		Use:   "plan ORDER.md --out NEW",
		Short: "Inventory an order's repository and write a starting recipe and review page",
		Long: `Inventory the instruction files, agents and skills in the order's repository
(--root, default the current directory) and write NEW/recipe.json (every
source, whole, with the order body as its task), NEW/plan.json (sizes,
sections and the assessment's findings) and NEW/index.html (a review page).
Nothing is cut and no model is called: choosing what to keep or drop is the
reviewer's job. Edit recipe.json, check it with hev context build, then
dispatch with --context-file.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if out == "" {
				return fmt.Errorf("--out is required")
			}
			text, err := os.ReadFile(args[0])
			if err != nil {
				return err
			}
			if _, err := dispatch.Parse(string(text)); err != nil {
				return fmt.Errorf("%s: %w", args[0], err)
			}
			p, err := weave.MakePlan(root, dispatch.OrderIntent(string(text)))
			if err != nil {
				return err
			}
			if len(p.Files) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "No instruction files, agents or skills under %s: nothing to narrow; dispatch without a recipe.\n", root)
				return nil
			}
			if err := weave.PublishPlan(out, p); err != nil {
				return err
			}
			p.Summary(cmd.OutOrStdout())
			fmt.Fprintf(cmd.OutOrStdout(), "plan → %s (recipe.json, plan.json, index.html)\n", out)
			return nil
		},
	}
	c.Flags().StringVar(&root, "root", ".", "the order's repository checkout")
	c.Flags().StringVar(&out, "out", "", "new output directory")
	return c
}

var contextShort = map[string]string{
	"assess":  "Discover instructions and skills and report deterministic findings",
	"extract": "Assess and copy discovered sources into a standalone tree",
	"build":   "Build a reproducible bundle from a recipe",
	"diff":    "Compare two bundles",
	"review":  "Serve a bundle's reviewer page on loopback",
}

// reviewRunArgs replaces --run NAME [--attempt N] with --bundle DIR for the
// run's recorded bundle. Other arguments pass through untouched.
func reviewRunArgs(args []string) ([]string, error) {
	var out []string
	run, attempt := "", 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		key, value, inline := strings.Cut(a, "=")
		if key != "--run" && key != "--attempt" {
			out = append(out, a)
			continue
		}
		if !inline {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("%s requires a value", key)
			}
			i++
			value = args[i]
		}
		if key == "--run" {
			run = value
			continue
		}
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 {
			return nil, fmt.Errorf("--attempt must be a positive attempt number")
		}
		attempt = n
	}
	if run == "" {
		if attempt != 0 {
			return nil, fmt.Errorf("--attempt requires --run")
		}
		return out, nil
	}
	for _, a := range out {
		if a == "--bundle" || strings.HasPrefix(a, "--bundle=") {
			return nil, fmt.Errorf("use --run or --bundle, not both")
		}
	}
	dir, err := dispatch.ContextBundleDir(run, attempt)
	if err != nil {
		return nil, err
	}
	return append(out, "--bundle", dir), nil
}

// contextSummary is hev context show's --json shape.
type contextSummary struct {
	Digest        string                   `json:"digest"`
	Repo          string                   `json:"repo"`
	Base          string                   `json:"base"`
	WorkspaceBase string                   `json:"workspace_base"`
	Recipe        string                   `json:"recipe,omitempty"`
	RecipeSHA256  string                   `json:"recipe_sha256"`
	RecipeCommit  string                   `json:"recipe_commit,omitempty"`
	Harness       string                   `json:"harness"`
	Model         string                   `json:"model,omitempty"`
	Run           string                   `json:"run,omitempty"`
	ArchivedAt    time.Time                `json:"archived_at"`
	Bytes         int                      `json:"bytes"`
	ContextBytes  int                      `json:"context_bytes"`
	Sources       []dispatch.ContextSource `json:"sources"`
}

func summarizeContext(a *dispatch.ArchivedContext) contextSummary {
	r := a.Record
	s := contextSummary{Digest: r.Digest, Repo: r.Repo, Base: r.Base, WorkspaceBase: r.WorkspaceBase, Recipe: r.Recipe, RecipeSHA256: r.RecipeSHA256,
		RecipeCommit: r.RecipeCommit, Harness: r.Harness, Model: r.Model, Run: r.Run, ArchivedAt: r.ArchivedAt,
		Bytes: len(a.BundleJSON) + len(a.Context) + len(a.Recipe), ContextBytes: len(a.Context), Sources: []dispatch.ContextSource{}}
	for _, f := range a.Bundle.Files {
		src := dispatch.ContextSource{Path: f.Path, Target: f.Target, SHA256: f.SHA256, Bytes: f.Bytes}
		if f.Selection != nil {
			src.SourceSHA256, src.SourceBytes = f.Selection.SourceSHA256, f.Selection.SourceBytes
			for _, k := range f.Selection.Kept {
				src.Kept = append(src.Kept, k.Heading)
			}
			for _, d := range f.Selection.Dropped {
				src.Dropped = append(src.Dropped, d.Heading)
			}
		}
		s.Sources = append(s.Sources, src)
	}
	return s
}

func newContextShowCommand() *cobra.Command {
	var asJSON bool
	c := &cobra.Command{
		Use:   "show DIGEST [--json]",
		Short: "Show an archived dispatch context by digest",
		Long: `Show the context a dispatch launched with, from the content-addressed
archive (~/.hev/contexts, or $HEV_CONTEXT_ARCHIVE_DIR), fetching it from the
workspace's Layer mirror when this machine lacks it. DIGEST is the full
bundle digest or an unambiguous prefix of at least 8 hex digits, as
hev traces ls --context prints it. The snapshot is verified on read.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			a, err := dispatch.FindContext(args[0])
			if err != nil {
				return err
			}
			s := summarizeContext(a)
			w := cmd.OutOrStdout()
			if asJSON {
				enc := json.NewEncoder(w)
				enc.SetIndent("", "  ")
				return enc.Encode(s)
			}
			fmt.Fprintf(w, "Context %s\n", s.Digest)
			fmt.Fprintf(w, "  repo %s, base %s at %s\n", s.Repo, s.Base, s.WorkspaceBase)
			recipe := s.Recipe
			if recipe == "" {
				recipe = "recipe"
			}
			fmt.Fprintf(w, "  %s sha256 %s\n", recipe, s.RecipeSHA256)
			model := s.Harness
			if s.Model != "" {
				model += " " + s.Model
			}
			fmt.Fprintf(w, "  first run %s (%s), archived %s\n", defaultString(s.Run, "unknown"), model, s.ArchivedAt.Format(time.RFC3339))
			fmt.Fprintf(w, "  %d bytes archived, context.md %d bytes, %d sources:\n", s.Bytes, s.ContextBytes, len(s.Sources))
			for _, src := range s.Sources {
				size := fmt.Sprintf("%d bytes", src.Bytes)
				if src.SourceBytes > 0 {
					size = fmt.Sprintf("%d of %d bytes", src.Bytes, src.SourceBytes)
				}
				fmt.Fprintf(w, "    %s → %s, %s\n", src.Path, src.Target, size)
				if len(src.Kept) > 0 {
					fmt.Fprintf(w, "      kept: %s\n", strings.Join(src.Kept, "; "))
				}
				if len(src.Dropped) > 0 {
					fmt.Fprintf(w, "      dropped: %s\n", strings.Join(src.Dropped, "; "))
				}
			}
			fmt.Fprintf(w, "  export: hev context export %s --out DIR\n  replay: hev dispatch replay %s --dry-run\n", shortDigest(s.Digest), shortDigest(s.Digest))
			return nil
		},
	}
	c.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return c
}

func newContextExportCommand() *cobra.Command {
	var out string
	c := &cobra.Command{
		Use:   "export DIGEST --out NEW",
		Short: "Write an archived dispatch context out as a bundle directory",
		Long: `Materialize an archived context into the new directory NEW: bundle.json,
context.md, index.html, materialized/ and, when the context had one, the
pinned context-recipe.json. NEW works with hev context review --bundle NEW
and hev context diff --before NEW --after OTHER.`,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if out == "" {
				return fmt.Errorf("--out is required")
			}
			a, err := dispatch.FindContext(args[0])
			if err != nil {
				return err
			}
			if err := exportContext(out, a); err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Exported %s → %s\n", a.Record.Digest, out)
			return nil
		},
	}
	c.Flags().StringVar(&out, "out", "", "new output directory")
	return c
}

// exportContext publishes the bundle as Weave does, adds the pinned recipe,
// and checks the result loads back to the same digest. A failure leaves no
// directory behind.
func exportContext(out string, a *dispatch.ArchivedContext) error {
	if err := weave.Publish(out, a.Bundle); err != nil {
		return err
	}
	fail := func(err error) error {
		_ = os.RemoveAll(out)
		return err
	}
	if a.Recipe != nil {
		f, err := os.OpenFile(filepath.Join(out, "context-recipe.json"), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err != nil {
			return fail(err)
		}
		_, err = f.Write(a.Recipe)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return fail(err)
		}
	}
	b, err := weave.LoadBundle(out)
	if err != nil {
		return fail(err)
	}
	if b.Digest != a.Record.Digest {
		return fail(fmt.Errorf("exported bundle digest %s does not match %s", shortDigest(b.Digest), shortDigest(a.Record.Digest)))
	}
	return nil
}
