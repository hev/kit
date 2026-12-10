package license

import (
	"crypto/ed25519"
	"encoding/base64"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

// kitExpiry is the "exp" claim of kitPayload.
var kitExpiry = time.Date(2026, 12, 21, 0, 0, 0, 0, time.UTC)

const testFooter = `{"kid":"hl-2026a"}`

func ephemeralSet(t *testing.T) (KeySet, ed25519.PrivateKey) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	var key [ed25519.PublicKeySize]byte
	copy(key[:], public)
	return NewKeySet(map[string][ed25519.PublicKeySize]byte{"hl-2026a": key}), private
}

// Rule: a KeySet trusts exactly the keys it was built with.
func TestNewKeySetTrustsExactlyItsKeys(t *testing.T) {
	set, signer := ephemeralSet(t)
	token := signed(kitPayload, testFooter, signer)
	claims, err := set.Verify(token)
	if err != nil {
		t.Fatalf("custom key set refused its own key: %v", err)
	}
	if claims.Product != "" || claims.Subject != "customer" || claims.Tier != "commercial" ||
		!claims.Expires.Equal(kitExpiry) || !slices.Equal(claims.Features, []string{"kit", "rbac"}) || claims.Limits["runs"] != 10 {
		t.Fatalf("claims were not kept: %+v", claims)
	}

	other, otherSigner := ephemeralSet(t)
	if _, err := other.Verify(token); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("a different key under the same kid verified: %v", err)
	}
	for name, refusing := range map[string]KeySet{
		"zero value": {},
		"empty map":  NewKeySet(nil),
	} {
		if _, err := refusing.Verify(token); !errors.Is(err, ErrUntrustedKey) {
			t.Errorf("%s trusted an ephemeral key: %v", name, err)
		}
	}
	// Production and development trust the real hl-2026a key, not this one.
	for name, refusing := range map[string]KeySet{"production": Production(), "development": Development()} {
		if _, err := refusing.Verify(token); !errors.Is(err, ErrInvalidSignature) {
			t.Errorf("%s trusted an ephemeral key: %v", name, err)
		}
	}
	if _, err := Verify(signed(kitPayload, testFooter, otherSigner)); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("package Verify trusted an ephemeral key: %v", err)
	}
}

// Rule: NewKeySet copies its input, so the caller cannot change trust later.
func TestNewKeySetCopiesKeys(t *testing.T) {
	keys := map[string][ed25519.PublicKeySize]byte{}
	set := NewKeySet(keys)
	public, signer, _ := ed25519.GenerateKey(nil)
	var key [ed25519.PublicKeySize]byte
	copy(key[:], public)
	keys["hl-2026a"] = key
	if _, err := set.Verify(signed(kitPayload, testFooter, signer)); !errors.Is(err, ErrUntrustedKey) {
		t.Fatalf("mutating the input map changed trust: %v", err)
	}
}

// Rule: VerifyAt keeps a token up to and including its expiry, refuses it
// after, and Verify never checks the clock.
func TestVerifyAtRejectsOnlyAfterExpiry(t *testing.T) {
	set, signer := ephemeralSet(t)
	token := signed(kitPayload, testFooter, signer)
	for _, now := range []time.Time{kitExpiry.Add(-30 * 24 * time.Hour), kitExpiry.Add(-time.Second), kitExpiry} {
		if _, err := set.VerifyAt(token, now); err != nil {
			t.Errorf("valid at %s was refused: %v", now, err)
		}
	}
	for _, now := range []time.Time{kitExpiry.Add(time.Nanosecond), kitExpiry.Add(time.Second), kitExpiry.AddDate(1, 0, 0)} {
		claims, err := set.VerifyAt(token, now)
		if !errors.Is(err, ErrExpired) || claims.Subject != "" {
			t.Errorf("expired at %s was kept: %+v, %v", now, claims, err)
		}
	}
	if _, err := set.Verify(token); err != nil {
		t.Fatalf("Verify checked expiry: %v", err)
	}
	// Expiry is checked only after the signature: a forged token stays forged.
	forged := signed(strings.Replace(kitPayload, "customer", "forged", 1), testFooter, signer)
	forged = forged[:len(header)] + tamperBody(t, forged, func(body []byte) { body[len(body)-1] ^= 1 })
	if _, err := set.VerifyAt(forged, kitExpiry.AddDate(1, 0, 0)); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("expired forged token did not report the signature: %v", err)
	}
	// Package VerifyAt uses production trust before it looks at the clock.
	if _, err := VerifyAt(token, kitExpiry); !errors.Is(err, ErrInvalidSignature) {
		t.Fatalf("package VerifyAt trusted an ephemeral key: %v", err)
	}
}

// tamperBody decodes the body of token, applies edit, and returns the
// re-encoded "body.footer" remainder.
func tamperBody(t *testing.T, token string, edit func([]byte)) string {
	t.Helper()
	bodyPart, footerPart, _ := strings.Cut(strings.TrimPrefix(token, header), ".")
	body, err := base64.RawURLEncoding.DecodeString(bodyPart)
	if err != nil {
		t.Fatal(err)
	}
	edit(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + footerPart
}

// Rule: any change to a signed token's payload, signature or footer, and any
// token that is not strict PASETO v4.public, is refused without echoing it.
func TestTamperedAndMalformedTokensAreRefused(t *testing.T) {
	set, signer := ephemeralSet(t)
	token := signed(kitPayload, testFooter, signer)
	bodyPart, footerPart, _ := strings.Cut(strings.TrimPrefix(token, header), ".")
	sigStart := len(kitPayload)

	cases := map[string]struct {
		token string
		want  error
	}{
		"payload bit":     {header + tamperBody(t, token, func(b []byte) { b[12] ^= 1 }), ErrInvalidSignature},
		"payload claim":   {header + tamperBody(t, token, func(b []byte) { copy(b[strings.Index(kitPayload, "customer"):], "attacker") }), ErrInvalidSignature},
		"signature first": {header + tamperBody(t, token, func(b []byte) { b[sigStart] ^= 1 }), ErrInvalidSignature},
		"signature last":  {header + tamperBody(t, token, func(b []byte) { b[len(b)-1] ^= 0x80 }), ErrInvalidSignature},
		"signature zeroed": {header + tamperBody(t, token, func(b []byte) {
			clear(b[sigStart:])
		}), ErrInvalidSignature},
		"footer whitespace":   {header + bodyPart + "." + base64.RawURLEncoding.EncodeToString([]byte(testFooter+" ")), ErrInvalidSignature},
		"footer swapped kid":  {header + bodyPart + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"kid":"hk-2026a"}`)), ErrUntrustedKey},
		"footer not json":     {header + bodyPart + "." + base64.RawURLEncoding.EncodeToString([]byte("kid")), ErrInvalidToken},
		"footer empty kid":    {header + bodyPart + "." + base64.RawURLEncoding.EncodeToString([]byte(`{"kid":""}`)), ErrInvalidToken},
		"footer missing":      {header + bodyPart, ErrInvalidToken},
		"footer empty":        {header + bodyPart + ".", ErrInvalidToken},
		"prefix v3":           {"v3.public." + bodyPart + "." + footerPart, ErrInvalidToken},
		"prefix local":        {"v4.local." + bodyPart + "." + footerPart, ErrInvalidToken},
		"prefix uppercase":    {"V4.PUBLIC." + bodyPart + "." + footerPart, ErrInvalidToken},
		"prefix missing":      {bodyPart + "." + footerPart, ErrInvalidToken},
		"leading space":       {" " + token, ErrInvalidToken},
		"trailing newline":    {token + "\n", ErrInvalidToken},
		"body std base64":     {header + base64.StdEncoding.EncodeToString([]byte("x")) + "=." + footerPart, ErrInvalidToken},
		"body padded":         {header + bodyPart + "==." + footerPart, ErrInvalidToken},
		"body bad chars":      {header + "!!!!" + bodyPart + "." + footerPart, ErrInvalidToken},
		"body only signature": {header + base64.RawURLEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)) + "." + footerPart, ErrInvalidToken},
		"footer bad base64":   {header + bodyPart + ".%%%", ErrInvalidToken},
		"oversized":           {header + strings.Repeat("A", maxTokenSize) + "." + footerPart, ErrInvalidToken},
		"payload not json":    {signed("not json", testFooter, signer), ErrInvalidClaims},
		"payload no exp":      {signed(strings.Replace(kitPayload, `"exp":"2026-12-21T00:00:00Z",`, "", 1), testFooter, signer), ErrInvalidClaims},
		"payload no sub":      {signed(strings.Replace(kitPayload, `"sub":"customer",`, "", 1), testFooter, signer), ErrInvalidClaims},
		"payload layer only":  {signed(strings.Replace(kitPayload, `["kit","rbac"]`, `["rbac","agents"]`, 1), testFooter, signer), ErrMissingKitFeature},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			claims, err := set.Verify(tc.token)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if claims.Subject != "" || claims.Product != "" {
				t.Fatalf("refused token returned claims: %+v", claims)
			}
			if strings.Contains(err.Error(), bodyPart) || strings.Contains(err.Error(), "customer") {
				t.Fatal("error leaked token content")
			}
		})
	}
	// The untouched token still verifies, so each case above fails on its edit.
	if _, err := set.Verify(token); err != nil {
		t.Fatalf("untampered token refused: %v", err)
	}
}

// withFeatures returns kitPayload with its features claim replaced by the
// raw JSON features (or removed when features is "") and product, when not
// "", added.
func withFeatures(features, product string) string {
	payload := kitPayload
	if features == "" {
		payload = strings.Replace(payload, `,"features":["kit","rbac"]`, "", 1)
	} else {
		payload = strings.Replace(payload, `["kit","rbac"]`, features, 1)
	}
	if product != "" {
		payload = `{"product":` + product + `,` + payload[1:]
	}
	return payload
}

// Rule: a genuine token grants Kit exactly when its features claim contains
// the exact string "kit". The product claim, present or absent, decides
// nothing. Every entry point (set, package, development) agrees.
func TestKitFeatureGatesVerification(t *testing.T) {
	t.Setenv("HEV_LICENSE_TEST_PUBLIC_KEY_B64", "")
	set, signer := ephemeralSet(t)
	devSigner := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	type verifier struct {
		verify func(string) (Claims, error)
		footer string
		signer ed25519.PrivateKey
	}
	verifiers := map[string]verifier{
		"set":            {set.Verify, testFooter, signer},
		"set at":         {func(tok string) (Claims, error) { return set.VerifyAt(tok, kitExpiry) }, testFooter, signer},
		"development":    {Development().Verify, devFooter, devSigner},
		"development at": {func(tok string) (Claims, error) { return Development().VerifyAt(tok, kitExpiry) }, devFooter, devSigner},
	}
	kept := map[string]string{
		"kit only":           withFeatures(`["kit"]`, ""),
		"kit and rbac":       withFeatures(`["kit","rbac"]`, ""),
		"kit last":           withFeatures(`["rbac","agents","kit"]`, ""),
		"kit with product":   withFeatures(`["kit"]`, `"kit"`),
		"kit, layer product": withFeatures(`["kit","rbac"]`, `"layer"`),
		"kit, empty product": withFeatures(`["kit"]`, `""`),
		"kit twice":          withFeatures(`["kit","kit"]`, ""),
	}
	refused := map[string]string{
		"layer only":       withFeatures(`["rbac","agents"]`, ""),
		"empty":            withFeatures(`[]`, ""),
		"null":             withFeatures(`null`, ""),
		"absent":           withFeatures("", ""),
		"old kit product":  oldKitPayload,
		"kit product only": withFeatures(`["rbac"]`, `"kit"`),
		"uppercase":        withFeatures(`["Kit"]`, ""),
		"padded":           withFeatures(`["kit "]`, ""),
		"prefix":           withFeatures(`["kits","kit-pro"]`, ""),
		"empty string":     withFeatures(`[""]`, ""),
		"layer-prefixed":   withFeatures(`["layer:kit"]`, ""),
	}
	for vname, v := range verifiers {
		for name, payload := range kept {
			claims, err := v.verify(signed(payload, v.footer, v.signer))
			if err != nil || !claims.HasFeature(KitFeature) || claims.Subject != "customer" {
				t.Errorf("%s %s: kit license refused: %v", vname, name, err)
			}
		}
		for name, payload := range refused {
			claims, err := v.verify(signed(payload, v.footer, v.signer))
			if !errors.Is(err, ErrMissingKitFeature) || !errors.Is(err, ErrWrongProduct) {
				t.Errorf("%s %s: got %v, want ErrMissingKitFeature", vname, name, err)
			}
			if claims.Subject != "" || claims.HasFeature(KitFeature) || claims.Features != nil {
				t.Errorf("%s %s: refused token returned claims: %+v", vname, name, claims)
			}
			if err != nil && strings.Contains(err.Error(), "customer") {
				t.Errorf("%s %s: error leaked claims", vname, name)
			}
		}
	}
	// A features claim that is not a list of strings is malformed, not Layer only.
	if _, err := set.Verify(signed(withFeatures(`"kit"`, ""), testFooter, signer)); !errors.Is(err, ErrInvalidClaims) {
		t.Fatalf("string features claim: got %v, want ErrInvalidClaims", err)
	}
}

// Rule: Claims.HasFeature is an exact membership test.
func TestClaimsHasFeature(t *testing.T) {
	c := Claims{Features: []string{"kit", "rbac"}}
	if !c.HasFeature("kit") || !c.HasFeature("rbac") {
		t.Fatal("claimed features were not reported")
	}
	for _, name := range []string{"", "Kit", "agents", "ki"} {
		if c.HasFeature(name) {
			t.Errorf("unclaimed feature %q was reported", name)
		}
	}
	if (Claims{}).HasFeature("kit") {
		t.Fatal("empty claims reported kit")
	}
}

// Rule: an empty or blank token is missing, not malformed, on every entry point.
func TestMissingTokenIsReportedAsMissing(t *testing.T) {
	set, _ := ephemeralSet(t)
	for _, token := range []string{"", " ", "\t", "\n", " \r\n "} {
		for name, verify := range map[string]func(string) (Claims, error){
			"set":        set.Verify,
			"set at":     func(tok string) (Claims, error) { return set.VerifyAt(tok, kitExpiry) },
			"package":    Verify,
			"package at": func(tok string) (Claims, error) { return VerifyAt(tok, kitExpiry) },
		} {
			if _, err := verify(token); !errors.Is(err, ErrMissingToken) {
				t.Errorf("%s %q: got %v, want ErrMissingToken", name, token, err)
			}
		}
	}
	if _, err := set.Verify("v4.public."); errors.Is(err, ErrMissingToken) || !errors.Is(err, ErrInvalidToken) {
		t.Fatalf("a bare header is malformed, not missing: %v", err)
	}
}
