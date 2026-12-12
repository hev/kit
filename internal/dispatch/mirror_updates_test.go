package dispatch

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/hev/kit/internal/steer"
)

func TestLiveOrderUpdatesReplay(t *testing.T) {
	root := t.TempDir()
	m := Meta{Order: Order{Name: "quartz", Host: "oven"}, Start: time.Now().UTC()}
	store := steer.RunStore(root, m.Name)
	msg, err := store.Enqueue(steer.Urgent, "amber /home/private "+mirrorTestKey, "owner", steer.ToolBoundary, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = store.Update(msg.ID, func(m *steer.Message) { m.State = steer.Injected; m.Injected = &steer.Mark{At: time.Now().UTC()} }); err != nil {
		t.Fatal(err)
	}
	if _, err = store.Ack(msg.ID, "worker"); err != nil {
		t.Fatal(err)
	}
	halt, err := store.Enqueue(steer.HaltL, "amber", "owner", steer.TurnBoundary, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if deliverByInterrupt(store, halt.ID, func() error { return errors.New("unreachable") }) == nil {
		t.Fatal("failure lost")
	}
	updates := mirrorUpdates(root, m)
	if len(updates) != 5 || updates[2].Outcome != "acked" || updates[2].Actor != "worker" || updates[4].Outcome != "delivery-failed" || !reflect.DeepEqual(updates, mirrorUpdates(root, m)) {
		t.Fatalf("bad replay: %d events", len(updates))
	}
	raw, _ := json.Marshal(updates)
	if strings.Contains(string(raw), "private") || strings.Contains(string(raw), mirrorTestKey) {
		t.Fatal("leaked update")
	}
	if file := os.Getenv("KIT_TEST_UPDATES"); file != "" {
		if err := os.WriteFile(file, raw, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := WriteJSON(filepath.Join(root, m.Name, "decisions.json"), []Decision{{Key: "choice", Asked: time.Now().UTC(), Question: "amber", Resolved: time.Now().UTC(), Answer: "amber correction"}}); err != nil {
		t.Fatal(err)
	}
	if got := mirrorUpdates(root, m); len(got) != 7 || got[6].Outcome != "resolved" {
		t.Fatal("decision lost")
	}
}
