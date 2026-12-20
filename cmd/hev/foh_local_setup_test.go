package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/foh"
)

func TestFOHOfflineOffer(t *testing.T) {
	for _, tc := range []struct {
		name, answer                            string
		capability                              foh.LocalCapability
		interactive, once, accept, probe, setup bool
	}{
		{name: "server accept", answer: "yes\n", capability: foh.LocalCapability{BaseURL: "http://127.0.0.1:8080/v1"}, interactive: true, accept: true, probe: true},
		{name: "hardware accept", answer: "y\n", capability: foh.LocalCapability{Hardware: "Apple Silicon with 32 GB unified memory"}, interactive: true, accept: true, probe: true, setup: true},
		{name: "decline", answer: "n\n", capability: foh.LocalCapability{Hardware: "NVIDIA GPU with 24 GB VRAM"}, interactive: true, probe: true},
		{name: "underpowered", interactive: true, probe: true},
		{name: "non-TTY", capability: foh.LocalCapability{Hardware: "usable"}},
		{name: "once", interactive: true, once: true, capability: foh.LocalCapability{Hardware: "usable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			for _, env := range []string{"HEV_API_KEY", "HEV_FOH_LOCAL_BASE_URL", "HEV_FOH_LOCAL_API_KEY"} {
				t.Setenv(env, "")
			}
			path := filepath.Join(home, "config.toml")
			const original = "# preserve this\n[other]\nsetting = 'keep'\n"
			if err := os.WriteFile(path, []byte(original), 0600); err != nil {
				t.Fatal(err)
			}
			var output bytes.Buffer
			probes := 0
			opts := fohOfflineOffer{interactive: tc.interactive, once: tc.once, in: strings.NewReader(tc.answer), out: &output, configPath: path, statePath: filepath.Join(home, "state", "dismissed"), probe: func(context.Context) foh.LocalCapability { probes++; return tc.capability }}
			cfg, err := offerFOHOffline(context.Background(), foh.Config{}, opts)
			if (err != nil) != tc.setup {
				t.Fatalf("offer error: %v", err)
			}
			if (probes > 0) != tc.probe {
				t.Fatalf("probed %d times", probes)
			}
			data, readErr := os.ReadFile(path)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !strings.HasPrefix(string(data), original) {
				t.Fatalf("existing config changed: %s", data)
			}
			if tc.accept {
				if !cfg.HasProviderConfiguration() || !strings.Contains(string(data), "[foh.local]") {
					t.Fatalf("no local config: %s", data)
				}
				p, err := cfg.Gateway(context.Background())
				if err != nil || p.ID() != "local" {
					t.Fatalf("configured gateway: %v %v", p, err)
				}
				if tc.setup && !strings.Contains(output.String(), "llama-server") {
					t.Fatal("missing setup guidance")
				}
				return
			}
			if string(data) != original {
				t.Fatal("decline modified config")
			}
			if tc.interactive && !tc.once && tc.capability.Usable() {
				if _, err := os.Stat(opts.statePath); err != nil {
					t.Fatal("dismissal not persisted")
				}
				output.Reset()
				if _, err := offerFOHOffline(context.Background(), foh.Config{}, opts); err != nil {
					t.Fatal(err)
				}
				if probes != 1 || output.Len() != 0 {
					t.Fatal("dismissal did not suppress prompt/probe")
				}
				if _, err := cfg.Gateway(context.Background()); err == nil {
					t.Fatal("decline should fall through to credential error")
				}
			} else if strings.Contains(output.String(), "[y/N]") {
				t.Fatal("unexpected prompt")
			}
			if tc.name == "underpowered" && !strings.Contains(output.String(), "LAN") {
				t.Fatal("missing LAN hint")
			}
		})
	}
}

func TestFOHOfflineOfferSkipsConfiguredProvider(t *testing.T) {
	for _, name := range []string{"hosted", "local", "disabled", "empty table", "env"} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("HEV_API_KEY", "")
			t.Setenv("HEV_FOH_LOCAL_BASE_URL", "")
			path := filepath.Join(home, "config.toml")
			cfg := foh.Config{}
			switch name {
			case "hosted":
				cfg.Kit.Key = "hev_key"
			case "local":
				cfg.Local.BaseURL = "http://localhost:8000/v1"
			case "disabled":
				disabled := false
				cfg.Local.Enabled = &disabled
			case "empty table":
				if err := os.WriteFile(path, []byte("[foh.local]\n"), 0600); err != nil {
					t.Fatal(err)
				}
				var err error
				cfg, err = foh.LoadConfig(path)
				if err != nil {
					t.Fatal(err)
				}
			case "env":
				t.Setenv("HEV_FOH_LOCAL_BASE_URL", "http://localhost:8000/v1")
			}
			_, err := offerFOHOffline(context.Background(), cfg, fohOfflineOffer{interactive: true, configPath: path, statePath: filepath.Join(home, "dismissed"), probe: func(context.Context) foh.LocalCapability {
				t.Fatal("probed configured provider")
				return foh.LocalCapability{}
			}})
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}
