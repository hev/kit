package peers

import (
	"io"
	"net"
	"net/http"
	"testing"
	"time"
)

// Rule: stopping hevd's listener (as the daemon does right before it
// re-executes onto a new build) lets a request in flight finish, such as a
// dispatch RPC whose `hev dispatch rpc` child is admitting a run, and
// refuses new ones; a request still running past the bound is cut off, so
// the update is not held up indefinitely.
func TestDrainServerFinishesInFlightRequestsWithinBound(t *testing.T) {
	for _, c := range []struct {
		name     string
		work     time.Duration
		bound    time.Duration
		finished bool
	}{
		{"finishes in flight", 300 * time.Millisecond, 5 * time.Second, true},
		{"cut off past the bound", 5 * time.Second, 200 * time.Millisecond, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			started := make(chan struct{})
			release := make(chan struct{})
			srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				close(started)
				select {
				case <-time.After(c.work):
				case <-release:
					return
				}
				io.WriteString(w, "admitted")
			})}
			defer close(release)
			done := make(chan struct{})
			go func() { _ = srv.Serve(ln); close(done) }()
			type result struct {
				body string
				err  error
			}
			got := make(chan result, 1)
			client := &http.Client{Timeout: 10 * time.Second}
			go func() {
				resp, err := client.Get("http://" + ln.Addr().String() + "/")
				if err != nil {
					got <- result{err: err}
					return
				}
				defer resp.Body.Close()
				b, err := io.ReadAll(resp.Body)
				got <- result{string(b), err}
			}()
			<-started
			begin := time.Now()
			drainServer(srv, c.bound)
			<-done
			took := time.Since(begin)
			r := <-got
			if c.finished && (r.err != nil || r.body != "admitted") {
				t.Fatalf("in-flight request cut off: %q %v", r.body, r.err)
			}
			if !c.finished && (r.err == nil || took > c.bound+2*time.Second) {
				t.Fatalf("drain waited %s past its bound %s: %q %v", took, c.bound, r.body, r.err)
			}
			// New requests are refused once draining has begun.
			if resp, err := client.Get("http://" + ln.Addr().String() + "/"); err == nil {
				resp.Body.Close()
				t.Fatal("served a request after the drain")
			}
		})
	}
}
