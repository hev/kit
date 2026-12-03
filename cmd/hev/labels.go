package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

func init() {
	rootCmd.AddCommand(newLabelCmd(), newRetroCmd())
}

func newLabelCmd() *cobra.Command {
	var label runLabel
	var good, exclude, asJSON bool
	cmd := &cobra.Command{
		Use:   "label <id>",
		Short: "Label a run, session, or turn",
		RunE: func(cmd *cobra.Command, args []string) error {
			verdicts := 0
			for _, set := range []bool{good, cmd.Flags().Changed("bad"), exclude} {
				if set {
					verdicts++
				}
			}
			if verdicts != 1 {
				return errors.New("use exactly one of --good, --bad <reason>, or --exclude")
			}
			update := label
			switch {
			case good:
				update.Verdict = "gold"
			case exclude:
				update.Verdict = "exclude"
			default:
				update.Verdict = "bad"
				if strings.TrimSpace(update.Reason) == "" {
					return errors.New("--bad requires a reason")
				}
			}
			return saveRunLabel(cmd, args[0], update, asJSON)
		},
	}
	labelTargetFlags(cmd, &label.Kind, &asJSON)
	flags := cmd.Flags()
	flags.BoolVar(&good, "good", false, "Label as gold")
	flags.StringVar(&label.Reason, "bad", "", "Label as bad and record a reason")
	flags.BoolVar(&exclude, "exclude", false, "Exclude from the retro")
	flags.StringVar(&label.Note, "note", "", "Add a note")
	flags.BoolVar(&label.PinnedEval, "pin-eval", false, "Pin as a regression eval")
	flags.StringVar(&label.EvalRule, "rule", "", "Regression eval rule (with --pin-eval)")
	return cmd
}

func newEvalPinCmd() *cobra.Command {
	label := runLabel{PinnedEval: true}
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "pin <id>",
		Short: "Pin a run, session, or turn as a regression eval",
		RunE: func(cmd *cobra.Command, args []string) error {
			return saveRunLabel(cmd, args[0], label, asJSON)
		},
	}
	labelTargetFlags(cmd, &label.Kind, &asJSON)
	cmd.Flags().StringVar(&label.EvalRule, "rule", "", "Regression eval rule")
	return cmd
}

func newRetroCmd() *cobra.Command {
	root := &cobra.Command{Use: "retro", Short: "Check retro readiness"}
	var asJSON bool
	status := &cobra.Command{
		Use:   "status",
		Short: "Show verdict and pinned eval counts",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 0 {
				return errors.New("retro status takes no positional arguments")
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			store, err := openRunLabels(cmd.Context())
			if err != nil {
				return err
			}
			counts, err := store.status(cmd.Context())
			if err != nil {
				return err
			}
			if asJSON {
				return json.NewEncoder(cmd.OutOrStdout()).Encode(counts)
			}
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "gold: %d  bad: %d  exclude: %d  pinned_evals: %d\n",
				counts.Gold, counts.Bad, counts.Exclude, counts.PinnedEvals)
			return err
		},
	}
	labelFlagErrors(status)
	status.Flags().BoolVar(&asJSON, "json", false, "Print JSON")
	root.AddCommand(status)
	return root
}

func labelTargetFlags(cmd *cobra.Command, kind *string, asJSON *bool) {
	cmd.Args = func(_ *cobra.Command, args []string) error {
		if len(args) != 1 || strings.TrimSpace(args[0]) == "" {
			return errors.New("provide exactly one nonempty target ID")
		}
		return nil
	}
	labelFlagErrors(cmd)
	cmd.Flags().StringVar(kind, "kind", "order", "Target kind (order, session, or turn)")
	cmd.Flags().BoolVar(asJSON, "json", false, "Print JSON")
}

func labelFlagErrors(cmd *cobra.Command) {
	cmd.SetFlagErrorFunc(func(cmd *cobra.Command, _ error) error {
		// pflag can echo supplied values. Refer to usage without printing input.
		return fmt.Errorf("invalid flags; see %s --help", cmd.CommandPath())
	})
}

func saveRunLabel(cmd *cobra.Command, id string, label runLabel, asJSON bool) error {
	switch label.Kind {
	case "order", "session", "turn":
	default:
		return errors.New("--kind must be order, session, or turn")
	}
	if label.PinnedEval && label.Verdict == "exclude" {
		return errors.New("--exclude cannot be combined with --pin-eval")
	}
	if label.PinnedEval && strings.TrimSpace(label.EvalRule) == "" {
		return errors.New("pinning an eval requires --rule <text>")
	}
	if !label.PinnedEval && cmd.Flags().Changed("rule") {
		return errors.New("--rule requires --pin-eval")
	}
	store, err := openRunLabels(cmd.Context())
	if err != nil {
		return err
	}
	label.ID = id
	label, err = store.save(cmd.Context(), label)
	if err != nil {
		return err
	}
	if asJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(label)
	}
	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Saved label for %s %s\n", label.Kind, label.ID)
	return err
}
