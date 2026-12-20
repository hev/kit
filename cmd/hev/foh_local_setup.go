package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/hev/kit/internal/foh"
	"golang.org/x/term"
)

// Keep all observations injectable: tests never probe host hardware or write
// host configuration, and redirected/one-shot invocations never ask questions.
type fohOfflineOffer struct {
	interactive bool
	once        bool
	in          io.Reader
	out         io.Writer
	configPath  string
	statePath   string
	probe       func(context.Context) foh.LocalCapability
}

func fohInteractive(in io.Reader, out io.Writer) bool {
	input, ok := in.(*os.File)
	if !ok {
		return false
	}
	output, ok := out.(*os.File)
	if !ok {
		return false
	}
	return term.IsTerminal(int(input.Fd())) && term.IsTerminal(int(output.Fd()))
}

func offerFOHOffline(ctx context.Context, cfg foh.Config, opts fohOfflineOffer) (foh.Config, error) {
	if opts.once || !opts.interactive || cfg.HasProviderConfiguration() {
		return cfg, nil
	}
	if _, err := os.Stat(opts.statePath); err == nil {
		return cfg, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return cfg, nil
	}
	capability := opts.probe(ctx)
	if !capability.Usable() {
		fmt.Fprintln(opts.out, "Tip: [foh.local].base_url can also point to an inference server on your LAN.")
		return cfg, nil
	}
	detected := capability.Hardware
	if capability.BaseURL != "" {
		detected = "a local OpenAI-compatible server at " + capability.BaseURL
	}
	fmt.Fprintf(opts.out, "Detected %s. Enable offline mode? [y/N] ", detected)
	line, err := bufio.NewReader(opts.in).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return cfg, errors.New("could not read offline mode choice")
	}
	if answer := strings.ToLower(strings.TrimSpace(line)); answer != "y" && answer != "yes" {
		if err := os.MkdirAll(filepath.Dir(opts.statePath), 0700); err != nil {
			return cfg, errors.New("could not save offline mode dismissal")
		}
		if err := os.WriteFile(opts.statePath, []byte("dismissed\n"), 0600); err != nil {
			return cfg, errors.New("could not save offline mode dismissal")
		}
		return cfg, nil
	}
	base := capability.BaseURL
	if base == "" {
		base = "http://127.0.0.1:8000/v1"
	}
	raw, err := os.ReadFile(opts.configPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return cfg, errors.New("could not read configuration for offline mode")
	}
	// Refuse to clobber settings added while the prompt was open.
	current, err := foh.LoadConfig(opts.configPath)
	if err != nil {
		return cfg, err
	}
	if current.HasProviderConfiguration() {
		return cfg, errors.New("provider configuration changed while choosing offline mode; restart hev kit")
	}
	updated := append(append([]byte(nil), raw...), []byte(fmt.Sprintf("\n[foh.local]\nbase_url = %q\n", base))...)
	var decoded map[string]any
	if _, err := toml.Decode(string(updated), &decoded); err != nil {
		return cfg, errors.New("could not preserve configuration while enabling offline mode")
	}
	if err := writeConfigFile(opts.configPath, updated); err != nil {
		return cfg, errors.New("could not save offline mode configuration")
	}
	cfg, err = foh.LoadConfig(opts.configPath)
	if err != nil {
		return cfg, err
	}
	if capability.BaseURL == "" {
		fmt.Fprintln(opts.out, "Offline mode enabled. Start an OpenAI-compatible server on 127.0.0.1:8000, then run hev kit again.")
		fmt.Fprintln(opts.out, "For example, with an installed llama-server and a downloaded GGUF model:")
		fmt.Fprintln(opts.out, "  llama-server -m /path/to/model.gguf --host 127.0.0.1 --port 8000")
		fmt.Fprintln(opts.out, "For another runtime or port, update [foh.local].base_url in your config.toml.")
		return cfg, errors.New("offline mode configured; local server setup required")
	}
	return cfg, nil
}
