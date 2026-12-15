package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/hev/kit/internal/choose"
	"github.com/spf13/cobra"
)

func init() { rootCmd.AddCommand(newChooseCmd()) }

func newChooseCmd() *cobra.Command {
	var mode, rules, extra, tool, toolArgs string
	var candidates []string
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "choose [PROMPT...]",
		Short: "Route a task or request a tool guard decision",
		RunE: func(cmd *cobra.Command, args []string) error {
			client, err := choose.Load()
			if err != nil {
				return err
			}
			if cmd.Flags().Changed("rules") {
				client.Config.Rules = rules
			}
			if cmd.Flags().Changed("candidates") {
				client.Config.Candidates = candidates
				if err := client.Config.Validate(); err != nil {
					return err
				}
			}
			print := func(result any, plain string) error {
				if asJSON {
					return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
				}
				_, err := fmt.Fprintln(cmd.OutOrStdout(), plain)
				return err
			}
			prompt := strings.Join(args, " ")
			switch mode {
			case "route":
				if len(args) == 0 {
					const limit = 64 << 10
					data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), limit+1))
					if err != nil || len(data) > limit {
						return errors.New("cannot read choose prompt within 64 KiB")
					}
					prompt = strings.TrimSpace(string(data))
				}
				if strings.TrimSpace(prompt) == "" {
					return errors.New("choose requires a prompt")
				}
				result, err := client.Route(cmd.Context(), choose.RouteRequest{Prompt: prompt, Context: extra})
				if err != nil {
					return err
				}
				return print(result, result.Choice)
			case "tool_guard":
				result, err := client.ToolGuard(cmd.Context(), choose.ToolGuardRequest{Prompt: prompt, Tool: tool, Args: toolArgs, Context: extra})
				if err != nil {
					return err
				}
				return print(result, result.Decision)
			default:
				return errors.New("choose mode must be route or tool_guard")
			}
		},
	}
	cmd.Flags().StringVar(&mode, "mode", "route", "Request mode (route or tool_guard)")
	cmd.Flags().StringSliceVar(&candidates, "candidates", nil, "Override routing candidates (harness[/model[/effort]])")
	cmd.Flags().StringVar(&rules, "rules", "", "Override the configured routing rules")
	cmd.Flags().StringVar(&extra, "context", "", "Additional context for the gateway")
	cmd.Flags().StringVar(&tool, "tool", "", "Tool name for tool_guard")
	cmd.Flags().StringVar(&toolArgs, "args", "", "Tool arguments for tool_guard")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the full decision as JSON")
	return cmd
}
