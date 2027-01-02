package dispatch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/hev/kit/internal/layerwire/journaltest"
)

func TestLayerNotices(t *testing.T) {
	now := memberNoticeTest(t)
	journaltest.Start(t)
	h := Host{NoticeHost: notificationHost(), NoticeMember: "alex"}
	pull := func(action string, ids ...string) []OrchestratorNotice {
		t.Helper()
		response, enabled, err := PullLayerNotices("alias", h, Request{Action: action, IDs: ids})
		if err != nil || !enabled {
			t.Fatal(err)
		}
		return response.Notices
	}
	for range 2 {
		for _, sender := range []string{"alex", "blair"} {
			if _, err := queueMemberNotice(replyTemplate, memberMeta("alpha", sender), Result{End: now}); err != nil {
				t.Fatal(err)
			}
		}
		s := OrchestratorSpec{Name: "alpha", Reply: "owner"}
		for _, key := range []string{"first", "second"} {
			if err := queueOrchestratorNotice(s, "event", key, "owner", key); err != nil {
				t.Fatal(err)
			}
		}
	}
	member := pull("member-notices")
	if len(member) != 1 {
		t.Fatal(member)
	}
	pull("member-notice-ack", member[0].ID)
	if got, err := PendingMemberNotices("alex"); err != nil || len(got) != 0 {
		t.Fatal(got, err)
	}
	if got, err := PendingMemberNotices("blair"); err != nil || len(got) != 1 {
		t.Fatal(got, err)
	}
	owners := pull("orchestrator-notices")
	if len(owners) != 2 {
		t.Fatal(owners)
	}
	pull("orchestrator-notice-ack", owners[0].ID)
	got, err := PendingOrchestratorNotices("alpha")
	if err != nil || len(got) != 1 || got[0].ID != owners[1].ID {
		t.Fatal(got, err)
	}
	if err := AckOrchestratorNotices([]string{got[0].ID}); err != nil {
		t.Fatal(err)
	}
	if got := pull("orchestrator-notices"); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestLayerNoticeAckDuringFlush(t *testing.T) {
	memberNoticeTest(t)
	journaltest.Start(t)
	s := OrchestratorSpec{Name: "alpha", Reply: "owner"}
	if err := queueOrchestratorNotice(s, "event", "key", "owner", "message"); err != nil {
		t.Fatal(err)
	}
	flushOrchestratorNotices(s, func(_ context.Context, n OrchestratorNotice) error {
		if n.Lease.IsZero() {
			t.Error("missing claim")
		}
		if err := AckOrchestratorNotices([]string{n.ID}); err != nil {
			t.Error(err)
		}
		return errors.New("lost response")
	})
	all, err := loadOrchestratorNotices(s.Name)
	if err != nil || len(all) != 1 || all[0].n.Status != "delivered" {
		t.Fatal(all, err)
	}
}

func TestLayerLastNotice(t *testing.T) {
	memberNoticeTest(t)
	journaltest.Start(t)
	s := OrchestratorSpec{Name: "alpha", Reply: "owner"}
	dir := OrchestratorDir(s.Name)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := queueOrchestratorNotice(s, "event", "key", "owner", "message"); err != nil {
		t.Fatal(err)
	}
	check := func(status string) string {
		t.Helper()
		var n OrchestratorNotice
		if err := readJSON(filepath.Join(dir, "last-notice.json"), &n); err != nil || n.Status != status {
			t.Fatal(n, err)
		}
		return n.ID
	}
	if err := AckOrchestratorNotices([]string{check("queued")}); err != nil {
		t.Fatal(err)
	}
	check("delivered")
}
