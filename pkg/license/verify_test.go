package license

import (
	"bytes"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"maps"
	"strings"
	"testing"
	"time"
)

// kitPayload is a unified license: no product claim, Kit granted by the
// "kit" feature alongside a hev layer feature.
const kitPayload = `{"sub":"customer","tier":"commercial","iat":"2026-11-20T00:00:00Z","exp":"2026-12-21T00:00:00Z","features":["kit","rbac"],"limits":{"runs":10}}`
const devFooter = `{"kid":"test-dev"}`

// oldKitPayload is the retired hk-2026a claim shape: product "kit" with no
// "kit" feature. It no longer grants Kit Pro.
const oldKitPayload = `{"product":"kit","sub":"customer","tier":"commercial","iat":"2026-11-20T00:00:00Z","exp":"2026-12-21T00:00:00Z","features":["workspaces"],"limits":{"runs":10}}`

// layerCeremonyKey is layer-license's PRODUCTION_PUBLIC_KEY for "hl-2026a"
// (hev/layer-pro crates/layer-license/src/lib.rs), and layerTestKey its
// TEST_PUBLIC_KEY for "test-dev". Kit must trust the same bytes.
const (
	layerCeremonyKey = "5a0506c71f548556abe8885926d2da802b89b606d0e003838e50294095a39655"
	layerTestKey     = "3b6a27bcceb6a42d62a3a8d02a6f0d73653215771de243a63ac048a18b59da29"
)

func signed(payload, footer string, signer ed25519.PrivateKey) string {
	var preauth bytes.Buffer
	preauth.Write([]byte{4, 0, 0, 0, 0, 0, 0, 0})
	for _, piece := range []string{"v4.public.", payload, footer, ""} {
		_ = binary.Write(&preauth, binary.LittleEndian, uint64(len(piece)))
		preauth.WriteString(piece)
	}
	sig := ed25519.Sign(signer, preauth.Bytes())
	return "v4.public." + base64.RawURLEncoding.EncodeToString(append([]byte(payload), sig...)) +
		"." + base64.RawURLEncoding.EncodeToString([]byte(footer))
}

func trustedKids(set KeySet) map[string]string {
	out := map[string]string{}
	for kid, key := range set.keys {
		out[kid] = hex.EncodeToString(key[:])
	}
	return out
}

// Rule: production trusts exactly the shared ceremony key "hl-2026a", byte
// for byte as layer-license has it; development adds exactly "test-dev".
// The retired Kit-only key ids are trusted by neither.
func TestTrustMatchesLayerLicenseCeremony(t *testing.T) {
	t.Setenv("HEV_LICENSE_TEST_PUBLIC_KEY_B64", "")
	if got := trustedKids(Production()); !maps.Equal(got, map[string]string{"hl-2026a": layerCeremonyKey}) {
		t.Fatalf("production trust does not match the hl-2026a ceremony: %v", got)
	}
	want := map[string]string{"hl-2026a": layerCeremonyKey, "test-dev": layerTestKey}
	if got := trustedKids(Development()); !maps.Equal(got, want) {
		t.Fatalf("development trust does not match layer-license: %v", got)
	}
	// The public development key belongs to the all-zero seed.
	devSigner := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	for _, kid := range []string{"hk-2026a", "hk-test-dev", "unknown", "HL-2026a", "test-dev "} {
		token := signed(kitPayload, `{"kid":"`+kid+`"}`, devSigner)
		for name, set := range map[string]KeySet{"production": Production(), "development": Development()} {
			if _, err := set.Verify(token); !errors.Is(err, ErrUntrustedKey) {
				t.Errorf("%s %q: got %v, want ErrUntrustedKey", name, kid, err)
			}
		}
	}
}

// Rule: development verifies "test-dev" tokens that grant kit; production
// never does, and every tampered or malformed form is refused without
// echoing the token.
func TestDevelopmentTrustAndRefusals(t *testing.T) {
	t.Setenv("HEV_LICENSE_TEST_PUBLIC_KEY_B64", "")
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	token := signed(kitPayload, devFooter, key)
	claims, err := Development().Verify(token)
	if err != nil || claims.Product != "" || !claims.HasFeature(KitFeature) || claims.Subject != "customer" || claims.Limits["runs"] != 10 {
		t.Fatalf("verified Kit claims were not kept: %v", err)
	}
	if _, err := Production().Verify(token); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("production trusted the development key: %v", err)
	}
	if _, err := Verify(token); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("package Verify trusted the development key: %v", err)
	}
	// A token signed by another key under the production kid is forged.
	if _, err := Production().Verify(signed(kitPayload, `{"kid":"hl-2026a"}`, key)); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("production accepted a forged hl-2026a token: %v", err)
	}
	bodyPart, footerPart, _ := strings.Cut(strings.TrimPrefix(token, header), ".")
	body, _ := base64.RawURLEncoding.DecodeString(bodyPart)
	body[10] ^= 1
	for name, invalid := range map[string]string{
		"layer only":       signed(strings.Replace(kitPayload, `["kit","rbac"]`, `["rbac","agents"]`, 1), devFooter, key),
		"old kit product":  signed(oldKitPayload, devFooter, key),
		"unknown kid":      signed(kitPayload, `{"kid":"unknown"}`, key),
		"wrong purpose":    strings.Replace(token, "public", "local", 1),
		"wrong version":    strings.Replace(token, "v4", "v3", 1),
		"short body":       header + "AA." + footerPart,
		"tampered payload": header + base64.RawURLEncoding.EncodeToString(body) + "." + footerPart,
		"tampered footer":  header + bodyPart + "." + base64.RawURLEncoding.EncodeToString([]byte(devFooter+" ")),
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := Development().Verify(invalid); err == nil || strings.Contains(err.Error(), invalid) {
				t.Fatal("invalid input was accepted or leaked")
			}
		})
	}
}

func TestOverrideChangesOnlyDevelopmentTrust(t *testing.T) {
	seed := make([]byte, ed25519.SeedSize)
	seed[0] = 1
	key := ed25519.NewKeyFromSeed(seed)
	t.Setenv("HEV_LICENSE_TEST_PUBLIC_KEY_B64", base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
	if _, err := Development().Verify(signed(kitPayload, devFooter, key)); err != nil {
		t.Fatal(err)
	}
	if got := trustedKids(Development())["hl-2026a"]; got != layerCeremonyKey {
		t.Fatal("the override changed the production key inside development trust")
	}
	for _, footer := range []string{devFooter, `{"kid":"hl-2026a"}`, `{"kid":"hk-test-dev"}`} {
		if _, err := Production().Verify(signed(kitPayload, footer, key)); err == nil {
			t.Fatal("production accepted overridden public key")
		}
	}
	// A malformed override keeps no development key rather than a wrong one.
	t.Setenv("HEV_LICENSE_TEST_PUBLIC_KEY_B64", "not base64")
	if _, err := Development().Verify(signed(kitPayload, devFooter, key)); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("malformed override still trusted a development key: %v", err)
	}
}

func TestTimelineKeepsInclusiveDeadlinesAndTrialSkipsGrace(t *testing.T) {
	exp := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		now  time.Time
		tier string
		want Timeline
	}{
		{exp.Add(-time.Second), "trial", Timeline{State: Licensed, SecondsToDeadline: 1}},
		{exp, "trial", Timeline{State: Licensed}},
		{exp.Add(time.Second), "trial", Timeline{State: Floor}},
		{exp.Add(time.Second), "commercial", Timeline{State: Grace, SecondsToDeadline: 1209599, GraceSecondsRemaining: 1209599}},
		{exp.Add(DefaultGrace), "commercial", Timeline{State: Grace}},
		{exp.Add(DefaultGrace + time.Second), "commercial", Timeline{State: Floor}},
	} {
		if got := Evaluate(tc.now, exp, tc.tier, DefaultGrace); got != tc.want {
			t.Errorf("%s at %s: got %+v, want %+v", tc.tier, tc.now, got, tc.want)
		}
	}
	if ClampGrace(time.Hour) != time.Hour || ClampGrace(-time.Hour) != 0 || ClampGrace(2*DefaultGrace) != DefaultGrace {
		t.Fatal("grace was not clamped to the supported range")
	}
}
