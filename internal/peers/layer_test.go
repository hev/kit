package peers

import (
	"context"
	"github.com/hev/kit/internal/layerwire"
	"io"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/hev/kit/internal/layerwire/journaltest"
)

func TestLayerPeers(t *testing.T) {
	journaltest.Start(t)
	a, send := fixture(t)
	b, receive := fixture(t)
	a.Storage.(*LayerStore).Host = "local"
	b.Host = "mini"
	b.Storage.(*LayerStore).Host = b.Host
	a.Transport = nil
	b.Transport = nil
	ctx := context.Background()
	if err := b.PollLayer(ctx); err != nil {
		t.Fatal(err)
	}
	if out, err := send("", "ls", "--everywhere", "--json"); err != nil || !strings.Contains(out, "mini/desk") {
		t.Fatal(out, err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, err := send("hello", "send", "mini/desk", "-", "--from", "local/desk", "--id", "same"); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if _, err := send("", "send", "mini/desk", "different", "--from", "local/desk", "--id", "same"); err == nil {
		t.Fatal("accepted conflicting retry")
	}
	if out, err := receive("", "inbox", "--count"); err != nil || out != "1\n" {
		t.Fatal(out, err)
	}
	if out, err := send("", "inbox", "--session", "mini/desk", "--peek", "--json"); err != nil || !strings.Contains(out, "hello") {
		t.Fatal(out, err)
	}
	for _, action := range []string{"consume", "ack"} {
		for range 5 {
			wg.Go(func() {
				if _, err := receive("", "inbox", action, "same"); err != nil {
					t.Error(err)
				}
			})
		}
		wg.Wait()
	}
	rows, err := b.store().Rows(b.path("desk") + ".receipts.jsonl")
	if err != nil || len(rows) != 2 {
		t.Fatal(rows, err)
	}
	if out, err := receive("", "inbox", "--pending", "--json"); err != nil || strings.Contains(out, "hello") {
		t.Fatal(out, err)
	}
	if _, err := send("", "chat", "new", "mini/desk", "--title", "review", "-m", "ready"); err != nil {
		t.Fatal(err)
	}
	for _, call := range []func(string, ...string) (string, error){send, receive} {
		if out, err := call("", "chat", "ls"); err != nil || !strings.Contains(out, "review") {
			t.Fatal(out, err)
		}
	}
	if out, err := receive("", "inbox", "--peek", "--json"); err != nil || !strings.Contains(out, "ready") {
		t.Fatal(out, err)
	}
	for _, engine := range []*Engine{a, b} {
		if files, err := os.ReadDir(engine.State); err != nil || len(files) != 0 {
			t.Fatal(files, err)
		}
	}
}

func TestLayerTerminalClaim(t *testing.T) {
	journaltest.Start(t)
	a, send := fixture(t)
	b, _ := fixture(t)
	b.Host = "mini"
	b.Storage.(*LayerStore).Host = b.Host
	a.Transport = nil
	old := b.Command
	pastes := 0
	b.Command = func(ctx context.Context, name string, in io.Reader, args ...string) (string, error) {
		switch args[0] {
		case "load-buffer", "delete-buffer", "send-keys":
			return "", nil
		case "paste-buffer":
			pastes++
			return "", nil
		}
		out, err := old(ctx, name, in, args...)
		return strings.ReplaceAll(out, "\x1fon\x1f", "\x1foff\x1f"), err
	}
	ctx := context.Background()
	for range 2 {
		if err := b.PollLayer(ctx); err != nil {
			t.Fatal(err)
		}
		if _, err := send("", "send", "mini/desk", "wake", "--from", "local/desk", "--id", "wake"); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.PollLayer(ctx); err != nil {
		t.Fatal(err)
	}
	if pastes != 1 {
		t.Fatal(pastes)
	}
}

func TestLayerPresenceRefresh(t *testing.T) {
	journaltest.Start(t)
	e, _ := fixture(t)
	s := e.Storage.(*LayerStore)
	for range 3 {
		if err := e.PollLayer(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.publish([]Peer{{Session: "new"}}); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Documents("presence", s.Host, "inventory")
	if err != nil || len(rows) != 1 {
		t.Fatal(rows, err)
	}
	stale := rows[0]
	stale.Created--
	if ok, err := s.UpsertLatest(stale); ok || err != nil {
		t.Fatal(ok, err)
	}
	inv, err := s.inventory(s.Host)
	if err != nil || len(inv[s.Host].Panes) != 1 || inv[s.Host].Panes[0].Session != "new" {
		t.Fatal(inv, err)
	}
}

func TestLayerLargePayload(t *testing.T) {
	journaltest.Start(t)
	j := layerwire.PeerJournal()
	value := strings.Repeat("a", 8192)
	d, err := layerwire.NewDocument("test", "mini", "stream", "key", value)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := j.Insert(d); !ok || err != nil {
		t.Fatal(ok, err)
	}
	read := func() layerwire.Document {
		t.Helper()
		rows, err := j.Documents("test", "mini", "stream")
		if err != nil || len(rows) != 1 {
			t.Fatal(rows, err)
		}
		return rows[0]
	}
	if got := read(); got != d {
		t.Fatal("payload mismatch")
	}
	if ok, err := j.Replace(read(), value+"b"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if got := read(); got.Payload != "\""+value+"b\"" || got.PayloadSHA == d.PayloadSHA {
		t.Fatal("replacement mismatch")
	}
	if ok, err := j.Replace(d, value); ok || err != nil {
		t.Fatal(ok, err)
	}
}
