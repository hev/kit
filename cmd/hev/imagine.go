package main

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/hev/kit/internal/imagine"
	"github.com/hev/kit/internal/termimg"
	"github.com/spf13/cobra"
)

func init() { rootCmd.AddCommand(newImagineCommand()) }

func newImagineCommand() *cobra.Command {
	var (
		req      imagine.Request
		noRender bool
	)
	cmd := &cobra.Command{
		Use:   `imagine "PROMPT"`,
		Short: "Generate images and show them inline in the terminal",
		Long: `Generate images with the configured generator and show them inline.

The generator is HEV_IMAGINE_CMD, then cmd under [imagine] in
~/.hev/config.toml, then the nano-banana skill script (run with node). It is
called as GENERATOR "PROMPT" [--n N] [--aspect R] [--model M] [--in PATH]...
[--out PATH] and must print each image path it writes on stdout.

Paths print one per line. On an interactive terminal the images also render
inline: Kitty graphics in Kitty, Ghostty and WezTerm (also through tmux with
allow-passthrough on), truecolor half-blocks elsewhere. Set
HEV_IMAGE_PROTOCOL=auto|kitty|halfblock|off to override.`,
		Example: `  hev imagine "a cozy alpine cabin in pixel art" --model flux
  hev imagine "four moods of the same lake" --n 4 --aspect 16:9
  hev imagine "add a snowman" --in cabin.png --out cabin-snow.png`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cmd.SilenceUsage = true
			req.Prompt = strings.Join(args, " ")
			if req.Timeout <= 0 || req.Timeout > 10*time.Minute {
				return fmt.Errorf("--timeout must be between 1s and 10m")
			}
			if err := req.Validate(); err != nil {
				return err
			}
			gen, err := imagine.Resolve(imagine.Lookup{})
			if err != nil {
				return err
			}
			if req.Dir, err = os.Getwd(); err != nil {
				return fmt.Errorf("working directory: %w", err)
			}
			if writerIsTTY(cmd.ErrOrStderr()) {
				fmt.Fprintf(cmd.ErrOrStderr(), "imagining with %s…\n", gen.Name())
			}
			res, err := gen.Run(cmd.Context(), req)
			if err != nil {
				return err
			}
			out := cmd.OutOrStdout()
			if r := inlineImageRenderer(out, noRender); r != nil {
				width := imageWidth(out)
				cols, rows := min(width-2, 80), 24
				if len(res.Paths) > 1 {
					cols, rows = max(8, (width-4)/2), 16
				}
				var blocks []termimg.Block
				for _, p := range res.Paths {
					p := p
					b, err := r.Render(p, func() ([]byte, error) { return readImageFile(p) }, cols, rows)
					if err != nil {
						fmt.Fprintf(cmd.ErrOrStderr(), "preview skipped: %v\n", err)
						continue
					}
					blocks = append(blocks, b)
				}
				writeImageBlocks(out, r, blocks, "", width)
			}
			for _, p := range res.Paths {
				fmt.Fprintln(out, p)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.IntVar(&req.N, "n", 1, fmt.Sprintf("Number of images, 1 to %d", imagine.MaxN))
	f.StringVar(&req.Aspect, "aspect", "", "Aspect ratio such as 1:1 or 16:9")
	f.StringVar(&req.Model, "model", "", "Generator model, for example flux, flash or pro")
	f.StringArrayVar(&req.Inputs, "in", nil, "Input image to edit or reference (repeatable)")
	f.StringVar(&req.Out, "out", "", "Output file")
	f.BoolVar(&noRender, "no-render", false, "Print paths only; never render images")
	f.DurationVar(&req.Timeout, "timeout", imagine.DefaultTimeout, "Give up on the generator after this long")
	return cmd
}
