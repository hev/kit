package peers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"syscall"
	"testing"
	"time"
)

// An unavailable address must recover and serve the authenticated handler;
// other bind failures must be refused without retrying.
func TestListenerBindRetry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		failures int
		bindErr  error
	}{
		{"available", 0, nil}, {"unavailable", 3, syscall.EADDRNOTAVAIL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			ready := make(chan net.Listener, 1)
			attempts := 0
			listen := func(ctx context.Context, network, address string) (net.Listener, error) {
				attempts++
				if attempts <= tc.failures {
					return nil, &net.OpError{Op: "listen", Err: fmt.Errorf("private-bind-value: %w", tc.bindErr)}
				}
				ln, err := (&net.ListenConfig{}).Listen(ctx, network, address)
				if err == nil {
					ready <- ln
				}
				return ln, err
			}
			var logs bytes.Buffer
			stop, err := startListener(ctx, NetworkConfig{Listen: "127.0.0.1:0", Token: strings.Repeat("x", 32)}, listen, time.Millisecond, slog.New(slog.NewTextHandler(&logs, nil)))
			if err != nil {
				t.Fatal(err)
			}
			defer stop()
			var ln net.Listener
			select {
			case ln = <-ready:
			case <-ctx.Done():
				t.Fatal("never bound")
			}
			client := &http.Client{Timeout: time.Second}
			resp, err := client.Get("http://" + ln.Addr().String() + "/v1/peers/enqueue")
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("status %d", resp.StatusCode)
			}
			cancel()
			stop()
			if attempts != tc.failures+1 {
				t.Fatalf("attempts %d", attempts)
			}
			if strings.Contains(logs.String(), "private-bind-value") || strings.Contains(logs.String(), ln.Addr().String()) {
				t.Fatal("logs leaked bind details")
			}
			if !strings.Contains(logs.String(), "peers listener bound") {
				t.Fatal("missing bound log")
			}
			if tc.failures > 0 && !strings.Contains(logs.String(), "waiting for bind address") {
				t.Fatal("missing waiting log")
			}
			if conn, err := net.DialTimeout("tcp", ln.Addr().String(), time.Second); err == nil {
				conn.Close()
				t.Fatal("listener survived cancellation")
			}
		})
	}
	for _, bindErr := range []error{syscall.EADDRINUSE, syscall.EACCES, errors.New("invalid address")} {
		attempts := 0
		_, err := startListener(context.Background(), NetworkConfig{Listen: "unused", Token: strings.Repeat("x", 32)}, func(context.Context, string, string) (net.Listener, error) { attempts++; return nil, bindErr }, time.Millisecond, slog.Default())
		if !errors.Is(err, bindErr) || attempts != 1 {
			t.Fatalf("non-transient error retried: %v, %d", err, attempts)
		}
	}
}

// Cancellation and explicit stop must interrupt even a long backoff.
func TestListenerBindRetryCancellation(t *testing.T) {
	for _, explicit := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		stop, err := startListener(ctx, NetworkConfig{Listen: "unused", Token: strings.Repeat("x", 32)}, func(context.Context, string, string) (net.Listener, error) { return nil, syscall.EADDRNOTAVAIL }, time.Hour, slog.Default())
		if err != nil {
			t.Fatal(err)
		}
		if !explicit {
			cancel()
		}
		done := make(chan struct{})
		go func() { stop(); close(done) }()
		select {
		case <-done:
		case <-time.After(time.Second):
			t.Fatal("stop stuck in backoff")
		}
		cancel()
	}
}

// A permanent failure after waiting must stop retrying and omit raw error data.
func TestListenerBindRetryPermanentFailure(t *testing.T) {
	var logs bytes.Buffer
	attempts := 0
	failed := make(chan struct{})
	logger := slog.New(bindFailureHandler{Handler: slog.NewTextHandler(&logs, nil), failed: failed})
	stop, err := startListener(context.Background(), NetworkConfig{Listen: "unused", Token: strings.Repeat("x", 32)}, func(context.Context, string, string) (net.Listener, error) {
		attempts++
		if attempts == 1 {
			return nil, syscall.EADDRNOTAVAIL
		}
		return nil, errors.New("private-bind-value")
	}, time.Millisecond, logger)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	select {
	case <-failed:
	case <-time.After(time.Second):
		t.Fatal("no retry")
	}
	stop()
	if attempts != 2 {
		t.Fatalf("attempts %d", attempts)
	}
	if !strings.Contains(logs.String(), "endpoint disabled") || strings.Contains(logs.String(), "private-bind-value") {
		t.Fatalf("unsafe or missing failure log: %s", logs.String())
	}
}

// Signal only after the terminal log is written, before the test cancels shutdown.
type bindFailureHandler struct {
	slog.Handler
	failed chan struct{}
}

func (h bindFailureHandler) Handle(ctx context.Context, r slog.Record) error {
	err := h.Handler.Handle(ctx, r)
	if r.Message == "peers listener bind failed; endpoint disabled" {
		close(h.failed)
	}
	return err
}
