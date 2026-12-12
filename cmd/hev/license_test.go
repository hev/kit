package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/internal/layerenv"
	"github.com/hev/kit/pkg/license"
)

func TestLicenseCommandsMaskConfiguredTokenAndKeepOSS(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_LICENSE", "")
	t.Setenv("HEV_LICENSE_REF", "")
	t.Setenv("HEVLAYER_LICENSE", "")
	t.Setenv("LAYER_LICENSE", "")
	cfg := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", cfg)
	const token = "v4.public.private-value.signature"
	if err := os.WriteFile(cfg, []byte("[license]\nkey = \""+token+"\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	configShowCmd.SetOut(&out)
	licenseCmd.SetOut(&out)
	licenseCmd.SetContext(t.Context())
	t.Cleanup(func() {
		configShowCmd.SetOut(nil)
		licenseCmd.SetOut(nil)
		licenseCmd.SetContext(context.Background())
	})
	for _, tc := range []struct {
		run  func() error
		want string
	}{
		{func() error { return configShowCmd.RunE(configShowCmd, nil) }, `"key": "[REDACTED]"`},
		{func() error { return licenseCmd.RunE(licenseCmd, nil) }, "floor (invalid Kit license token)"},
	} {
		out.Reset()
		if err := tc.run(); err != nil || strings.Contains(out.String(), token) || !strings.Contains(out.String(), tc.want) {
			t.Fatal("command failed or did not safely describe the Kit license")
		}
	}
}

// Rule: a license that reaches Kit only through the hev layer variables is
// verified by `hev license` and `hev pro`; one that production trust refuses
// (a token signed by any key other than hl-2026a, or one without "kit")
// leaves both on the OSS floor, and neither prints the token.
func TestLayerLicenseVariablesReachKitCommandsAndStayRedacted(t *testing.T) {
	for _, env := range []string{"HEVLAYER_LICENSE", "LAYER_LICENSE"} {
		t.Run(env, func(t *testing.T) {
			home := t.TempDir()
			for _, name := range layerenv.Names() {
				t.Setenv(name, "")
			}
			t.Setenv("HOME", home)
			t.Setenv("USERPROFILE", home)
			t.Setenv("HEV_CONFIG", filepath.Join(home, "config.toml"))
			t.Setenv("HEV_LICENSE", "")
			t.Setenv("HEV_LICENSE_REF", "")
			t.Setenv("HEVLAYER_LICENSE", "")
			t.Setenv("LAYER_LICENSE", "")
			const token = "v4.public.private-layer-value.signature"
			t.Setenv(env, token)

			var out bytes.Buffer
			licenseCmd.SetOut(&out)
			licenseCmd.SetContext(t.Context())
			proCmd.SetOut(&out)
			proCmd.SetContext(t.Context())
			t.Cleanup(func() {
				licenseCmd.SetOut(nil)
				licenseCmd.SetContext(context.Background())
				proCmd.SetOut(nil)
				proCmd.SetContext(context.Background())
			})
			if err := licenseCmd.RunE(licenseCmd, nil); err != nil {
				t.Fatal(err)
			}
			if got := out.String(); strings.Contains(got, "private-layer-value") ||
				!strings.Contains(got, "hev kit OSS") || !strings.Contains(got, "floor (invalid Kit license token)") {
				t.Fatalf("hev license did not verify the layer variable safely:\n%s", got)
			}
			out.Reset()
			if err := runPro(proCmd, true); err != nil {
				t.Fatal(err)
			}
			var result struct {
				Edition string         `json:"edition"`
				License license.Status `json:"license"`
			}
			if strings.Contains(out.String(), "private-layer-value") || json.Unmarshal(out.Bytes(), &result) != nil ||
				result.Edition != "hev kit OSS" || result.License.Entitled() || result.License.State != license.Floor {
				t.Fatalf("hev pro did not stay on the OSS floor safely:\n%s", out.String())
			}
		})
	}
}
