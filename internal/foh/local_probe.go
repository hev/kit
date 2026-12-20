package foh

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// LocalCapability describes hardware that can host a useful local model, or an
// already running OpenAI-compatible server. An empty value is inconclusive.
type LocalCapability struct {
	Hardware string
	BaseURL  string
}

func (c LocalCapability) Usable() bool { return c.Hardware != "" || c.BaseURL != "" }

const localProbeBudget = 40 * time.Millisecond

// ProbeLocalCapability does no discovery outside loopback. Work runs in
// parallel under a single budget, so unavailable runtimes cannot delay login.
func ProbeLocalCapability(ctx context.Context) LocalCapability {
	return probeLocalCapability(ctx, func(ctx context.Context) LocalCapability {
		return probeLocalHardware(ctx, runtime.GOOS, runtime.GOARCH, localProbeOutput)
	}, probeLocalRuntime)
}

func probeLocalCapability(ctx context.Context, hardware func(context.Context) LocalCapability, server func(context.Context, string) LocalCapability) LocalCapability {
	ctx, cancel := context.WithTimeout(ctx, localProbeBudget)
	defer cancel()
	results := make(chan LocalCapability, 4)
	go func() { results <- hardware(ctx) }()
	for _, base := range []string{"http://127.0.0.1:8000/v1", "http://127.0.0.1:11434/v1", "http://127.0.0.1:8080/v1"} {
		go func() { results <- server(ctx, base) }()
	}
	var found LocalCapability
	for range 4 {
		select {
		case value := <-results:
			if value.Hardware != "" {
				found.Hardware = value.Hardware
			}
			if found.BaseURL == "" && value.BaseURL != "" {
				found.BaseURL = value.BaseURL
			}
		case <-ctx.Done():
			return found
		}
	}
	return found
}

func localProbeOutput(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Millisecond
	return cmd.Output()
}

func probeLocalHardware(ctx context.Context, goos, arch string, output func(context.Context, string, ...string) ([]byte, error)) LocalCapability {
	switch {
	case goos == "darwin" && arch == "arm64":
		raw, err := output(ctx, "sysctl", "-n", "hw.memsize")
		if err == nil {
			if memory, err := strconv.ParseUint(strings.TrimSpace(string(raw)), 10, 64); err == nil && memory >= 24<<30 {
				return LocalCapability{Hardware: "Apple Silicon with " + strconv.FormatUint(memory>>30, 10) + " GB unified memory"}
			}
		}
	case goos == "linux":
		raw, err := output(ctx, "nvidia-smi", "--query-gpu=memory.total", "--format=csv,noheader,nounits")
		if err == nil {
			for _, line := range strings.Split(string(raw), "\n") {
				if mib, err := strconv.ParseUint(strings.TrimSpace(line), 10, 64); err == nil && mib >= 20*1024 {
					return LocalCapability{Hardware: "NVIDIA GPU with " + strconv.FormatUint(mib/1024, 10) + " GB VRAM"}
				}
			}
		}
	}
	return LocalCapability{}
}

func probeLocalRuntime(ctx context.Context, base string) LocalCapability {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/models", nil)
	if err != nil {
		return LocalCapability{}
	}
	// Ignore proxy variables so this probe stays entirely on this machine.
	transport := &http.Transport{Proxy: nil, DialContext: (&net.Dialer{}).DialContext, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return LocalCapability{}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return LocalCapability{}
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&body) != nil || body.Data == nil {
		return LocalCapability{}
	}
	return LocalCapability{BaseURL: base}
}
