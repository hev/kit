package foh

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestLocalHardwareProbeThresholds(t *testing.T) {
	for _, tc := range []struct {
		os, arch, raw string
		usable        bool
	}{
		{"darwin", "arm64", "25769803776", true},
		{"darwin", "arm64", "17179869184", false},
		{"darwin", "amd64", "68719476736", false},
		{"linux", "amd64", "20480\n", true},
		{"linux", "amd64", "8192\n24576\n", true},
		{"linux", "amd64", "12288\n", false},
		{"linux", "amd64", "not installed", false},
	} {
		t.Run(tc.os+tc.arch+tc.raw, func(t *testing.T) {
			capability := probeLocalHardware(context.Background(), tc.os, tc.arch, func(_ context.Context, name string, args ...string) ([]byte, error) {
				if tc.os == "linux" && name != "nvidia-smi" || tc.os == "darwin" && name != "sysctl" {
					t.Errorf("unexpected command %s", name)
				}
				return []byte(tc.raw), nil
			})
			if capability.Usable() != tc.usable {
				t.Fatalf("capability %+v, want %t", capability, tc.usable)
			}
		})
	}
	if got := probeLocalHardware(context.Background(), "linux", "amd64", func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("unavailable") }); got.Usable() {
		t.Fatal("probe failure reported usable")
	}
}

func TestLocalRuntimeProbe(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		usable bool
	}{
		{200, `{"data":[{"id":"model"}]}`, true},
		{200, `{"data":[]}`, true},
		{200, `<html>unrelated service</html>`, false},
		{401, `{"error":"auth required"}`, false},
		{302, ``, false},
	} {
		t.Run(fmt.Sprint(tc.status, tc.body), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v1/models" {
					t.Error(r.URL.Path)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			defer srv.Close()
			got := probeLocalRuntime(context.Background(), srv.URL+"/v1")
			if got.Usable() != tc.usable {
				t.Fatalf("capability %+v", got)
			}
		})
	}
}

func TestLocalProbeBudget(t *testing.T) {
	if localProbeBudget >= 50*time.Millisecond {
		t.Fatal("probe budget must stay below 50ms")
	}
	hardware := func(ctx context.Context) LocalCapability { <-ctx.Done(); return LocalCapability{} }
	server := func(ctx context.Context, base string) LocalCapability {
		if !strings.HasPrefix(base, "http://127.0.0.1:") {
			t.Errorf("probe left loopback: %s", base)
		}
		if strings.Contains(base, ":11434/") {
			return LocalCapability{BaseURL: base}
		}
		<-ctx.Done()
		return LocalCapability{}
	}
	got := probeLocalCapability(context.Background(), hardware, server)
	if got.BaseURL != "http://127.0.0.1:11434/v1" {
		t.Fatalf("capability %+v", got)
	}
}
