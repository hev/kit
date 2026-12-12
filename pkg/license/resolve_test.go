package license

import (
	"context"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/secrets"
	"github.com/hev/kit/internal/secrets/fakeazure"
)

func isolatedConfig(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("HEV_LICENSE", "")
	t.Setenv("HEV_LICENSE_REF", "")
	t.Setenv("HEVLAYER_LICENSE", "")
	t.Setenv("LAYER_LICENSE", "")
	t.Setenv("HEV_SECRETS_CACHE", "off")
	t.Setenv("HEV_SECRETS_READ_LOG", filepath.Join(home, "reads.log"))
	t.Setenv("HEV_SECRETS_COOLDOWN", filepath.Join(home, "cooldown.json"))
	t.Setenv("HEV_OP_TOKEN_FILE", filepath.Join(home, "absent-token"))
	cfg := filepath.Join(home, "config.toml")
	t.Setenv("HEV_CONFIG", cfg)
	return cfg
}

// Rule: the license source is the first set of HEV_LICENSE,
// HEV_LICENSE_REF, the [license] config table, HEVLAYER_LICENSE and
// LAYER_LICENSE. A Kit-specific source always shadows the layer variables;
// the layer variables are used only when no Kit source is set.
func TestKitConfigurationPrecedence(t *testing.T) {
	cfg := isolatedConfig(t)
	assertSource := func(step, key, ref string) {
		t.Helper()
		got, err := Configuration()
		if err != nil || got.Key != key || got.KeyRef != ref {
			t.Fatalf("%s: license source precedence changed", step)
		}
	}
	assertSource("nothing set", "", "")
	t.Setenv("LAYER_LICENSE", " v4.public.layer-old.footer ")
	assertSource("LAYER_LICENSE", "v4.public.layer-old.footer", "")
	t.Setenv("HEVLAYER_LICENSE", "v4.public.hevlayer.footer")
	assertSource("HEVLAYER_LICENSE over LAYER_LICENSE", "v4.public.hevlayer.footer", "")
	// A config file without a [license] key, or with blank values, is unset.
	for _, body := range []string{"", "[license]\n", "[license]\nkey = \"  \"\nkey_ref = \"\"\n"} {
		if err := os.WriteFile(cfg, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
		assertSource("blank config", "v4.public.hevlayer.footer", "")
	}
	if err := os.WriteFile(cfg, []byte("[license]\nkey_ref = \"op://vault/item/password\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	assertSource("config key_ref over layer", "", "op://vault/item/password")
	if err := os.WriteFile(cfg, []byte("[license]\nkey = \"v4.public.config.footer\"\nkey_ref = \"op://vault/item/password\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	assertSource("config over layer", "v4.public.config.footer", "op://vault/item/password")
	t.Setenv("HEV_LICENSE_REF", "secret://other")
	assertSource("HEV_LICENSE_REF over config", "", "secret://other")
	t.Setenv("HEV_LICENSE", "v4.public.preferred-token.footer")
	assertSource("HEV_LICENSE over all", "v4.public.preferred-token.footer", "")

	// An unreadable config is an error; it never silently falls back.
	t.Setenv("HEV_LICENSE", "")
	t.Setenv("HEV_LICENSE_REF", "")
	if err := os.WriteFile(cfg, []byte("[license\nkey = \"v4.public.config.footer\"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	got, err := Configuration()
	if err == nil || got != (Config{}) || strings.Contains(err.Error(), "v4.public") || strings.Contains(err.Error(), cfg) {
		t.Fatal("unreadable config fell back to layer variables or leaked")
	}
}

// Rule: an invalid token from any source stays on the floor, and neither
// the token nor a secret path reaches the projection or the reason.
func TestInvalidLicenseFromEverySourceStaysOnFloorRedacted(t *testing.T) {
	const token = "v4.public.private-config-token.footer"
	sources := map[string]func(t *testing.T, cfg string){
		"HEV_LICENSE":      func(t *testing.T, _ string) { t.Setenv("HEV_LICENSE", token) },
		"HEVLAYER_LICENSE": func(t *testing.T, _ string) { t.Setenv("HEVLAYER_LICENSE", token) },
		"LAYER_LICENSE":    func(t *testing.T, _ string) { t.Setenv("LAYER_LICENSE", token) },
		"config": func(t *testing.T, cfg string) {
			if err := os.WriteFile(cfg, []byte("[license]\nkey = \""+token+"\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, set := range sources {
		t.Run(name, func(t *testing.T) {
			cfg := isolatedConfig(t)
			set(t, cfg)
			s := Resolve(t.Context())
			body, err := os.ReadFile(projectionPath())
			if err != nil || s.Valid || s.Entitled() || s.State != Floor || s.Reason != ErrInvalidToken.Error() {
				t.Fatalf("invalid license was granted: %+v", s)
			}
			if !strings.Contains(string(body), `"state":"floor"`) || strings.Contains(string(body), "private-config-token") ||
				strings.Contains(string(body), cfg) || strings.Contains(s.Reason, "private-config-token") {
				t.Fatal("projection or reason leaked the token or config path")
			}
			info, err := os.Stat(projectionPath())
			if err != nil || (runtime.GOOS != "windows" && info.Mode().Perm() != 0600) {
				t.Fatal("license status must have private permissions")
			}
			if inspected, configured := Inspect(time.Now()); !configured || inspected.Entitled() {
				t.Fatal("Inspect granted or lost an invalid configured license")
			}
		})
	}
}

// useTrust makes Resolve and Inspect verify against an ephemeral
// "hl-2026a" key, standing in for the ceremony key, and returns its signer.
func useTrust(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var key [ed25519.PublicKeySize]byte
	copy(key[:], public)
	set := NewKeySet(map[string][ed25519.PublicKeySize]byte{"hl-2026a": key})
	trust = func() KeySet { return set }
	t.Cleanup(func() { trust = Production })
	return private
}

// unifiedPayload is a currently valid license with the given raw JSON
// features and no product claim.
func unifiedPayload(features string) string {
	now := time.Now().UTC()
	return `{"sub":"customer","tier":"commercial","iat":"` + now.Add(-time.Hour).Format(time.RFC3339) +
		`","exp":"` + now.Add(365*24*time.Hour).Format(time.RFC3339) + `","features":` + features + `}`
}

// Rule: one shared layer and kit license configured only through the layer
// variables grants Kit Pro when it claims "kit", and leaves Kit on the OSS
// floor when it does not, through Resolve, the projection and Inspect.
func TestSharedLayerLicenseGatesKitOnFeature(t *testing.T) {
	for _, env := range []string{"HEVLAYER_LICENSE", "LAYER_LICENSE", "HEV_LICENSE"} {
		t.Run(env, func(t *testing.T) {
			isolatedConfig(t)
			signer := useTrust(t)
			for _, features := range []string{`["kit"]`, `["kit","rbac"]`} {
				t.Setenv(env, signed(unifiedPayload(features), `{"kid":"hl-2026a"}`, signer))
				s := Resolve(t.Context())
				if !s.Entitled() || s.State != Licensed || !s.HasFeature(KitFeature) || s.Reason != "" {
					t.Fatalf("%s: kit license was not entitled: %+v", features, s)
				}
				if p := ReadProjection(time.Now()); !p.Entitled() || !p.HasFeature(KitFeature) {
					t.Fatalf("%s: projection lost entitlement", features)
				}
				if i, configured := Inspect(time.Now()); !configured || !i.Entitled() {
					t.Fatalf("%s: Inspect lost entitlement", features)
				}
			}
			for _, features := range []string{`["rbac","agents"]`, `[]`} {
				token := signed(unifiedPayload(features), `{"kid":"hl-2026a"}`, signer)
				t.Setenv(env, token)
				s := Resolve(t.Context())
				body, err := os.ReadFile(projectionPath())
				if err != nil || s.Entitled() || s.Valid || s.State != Floor || s.HasFeature("rbac") || s.Reason != ErrMissingKitFeature.Error() {
					t.Fatalf("%s: layer-only license left the floor: %+v", features, s)
				}
				if strings.Contains(string(body), token) || strings.Contains(string(body), "customer") || strings.Contains(string(body), "rbac") {
					t.Fatalf("%s: refused license leaked into the projection", features)
				}
				if ReadProjection(time.Now()).Entitled() {
					t.Fatalf("%s: projection granted a layer-only license", features)
				}
				if i, _ := Inspect(time.Now()); i.Entitled() {
					t.Fatalf("%s: Inspect granted a layer-only license", features)
				}
			}
		})
	}
}

func TestProjectionEntitlementRechecksTimelineWithoutResolver(t *testing.T) {
	isolatedConfig(t)
	exp := time.Now().UTC()
	s := floor("", exp)
	s.Valid = true
	s.Expires = &exp
	s.Tier = "trial"
	s.Features = []string{"workspaces"}
	s.Limits = map[string]uint64{"runs": 8}
	if err := writeProjection(s); err != nil {
		t.Fatal(err)
	}
	got := ReadProjection(exp)
	limit, ok := got.Limit("runs")
	if !got.Entitled() || !got.HasFeature("workspaces") || got.HasFeature("unknown") || !ok || limit != 8 {
		t.Fatal("current verified projection lost entitlement")
	}
	got = ReadProjection(exp.Add(time.Second))
	if _, ok := got.Limit("runs"); got.Entitled() || got.HasFeature("workspaces") || ok || got.Reason != "expired" {
		t.Fatal("expired trial projection retained entitlement")
	}
	if ReadProjection(exp.Add(secretTTL + time.Second)).Entitled() {
		t.Fatal("stale projection retained entitlement")
	}
}

func TestKeyVaultAndNeutralReferencesUseProviderRouting(t *testing.T) {
	cfg := isolatedConfig(t)
	fake := fakeazure.Start(t)
	fake.Env(t)
	t.Setenv(secrets.ManagerEnv, secrets.ManagerKeyVault)
	t.Setenv(secrets.VaultEnv, fakeazure.Vault)
	t.Setenv("HEV_LICENSE_REF", fakeazure.Ref())
	for i, ref := range []string{fakeazure.Ref(), "secret://" + fakeazure.Secret} {
		if i == 1 {
			t.Setenv("HEV_LICENSE_REF", "")
			if err := os.WriteFile(cfg, []byte("[license]\nkey_ref = \""+ref+"\"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		// The fake vault returns a non-license. The token diagnostic confirms
		// resolution succeeded and the value reached the production verifier.
		if s := Resolve(t.Context()); s.Reason != "invalid Kit license token" || s.Valid || fake.VaultGets() != i+1 {
			t.Fatalf("reference %d did not reach the vault and verifier", i)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := readReference(ctx, fakeazure.Ref()); err == nil {
		t.Fatal("cancelled context resolved a license")
	}
}

func TestOnePasswordReferenceHonorsCooldown(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake op is a POSIX executable")
	}
	isolatedConfig(t)
	bin := t.TempDir()
	path := filepath.Join(bin, "op")
	const script = `#!/bin/sh
IFS= read -r input || :
tail=${input##* }
printf 'v4.public.fixture.footer%s' "${tail#??}"
`
	if err := os.WriteFile(path, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	t.Setenv("OP_SERVICE_ACCOUNT_TOKEN", "fixture-service-account-token")
	t.Setenv("HEV_LICENSE_REF", "op://vault/item/password")
	if s := Resolve(t.Context()); s.Reason != "invalid Kit license token" {
		t.Fatalf("1Password fixture did not reach verifier: %s", s.Reason)
	}
	if err := secrets.NoteDirectResult(time.Now(), false, "daily rate limit exceeded"); err == nil {
		t.Fatal("fixture cooldown was not recorded")
	}
	if s := Resolve(t.Context()); s.Reason != "Kit license secret provider is in cooldown" || s.Entitled() {
		t.Fatal("1Password cooldown did not block a direct read")
	}
}
