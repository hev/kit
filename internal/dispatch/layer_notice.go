package dispatch

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/hev/kit/internal/layerwire"
)

const (
	memberJournal = "member_notice"
	ownerJournal  = "orchestrator_notice"
)

func cacheLayerNotice(name string, n *OrchestratorNotice) {
	dir := OrchestratorDir(name)
	if info, err := os.Stat(dir); err == nil && info.IsDir() {
		updateLastNotice(dir, n)
	}
}

func insertNotice(j *layerwire.Journal, kind, stream string, n OrchestratorNotice) error {
	d, err := layerwire.NewDocument(kind, notificationHost(), stream, n.ID, n)
	if err != nil {
		return err
	}
	inserted, err := j.Insert(d)
	if inserted && kind == ownerJournal {
		cacheLayerNotice(stream, &n)
	}
	return err
}

func layerNotices(j *layerwire.Journal, kind, host, stream string) ([]noticeFile, error) {
	docs, err := j.Documents(kind, host, stream)
	if err != nil {
		return nil, err
	}
	var result []noticeFile
	for _, d := range docs {
		var n OrchestratorNotice
		if err := json.Unmarshal([]byte(d.Payload), &n); err != nil {
			return nil, err
		}
		if n.ID == "" || kind == ownerJournal && n.Orchestrator != d.Stream {
			return nil, fmt.Errorf("invalid Layer notice")
		}
		result = append(result, noticeFile{n.ID, n})
	}
	slices.SortFunc(result, func(a, b noticeFile) int {
		if c := a.n.Created.Compare(b.n.Created); c != 0 {
			return c
		}
		return strings.Compare(a.n.ID, b.n.ID)
	})
	return result, nil
}

func changeLayerNotice(j *layerwire.Journal, kind, host, stream, id string, fn func(*OrchestratorNotice) bool) (OrchestratorNotice, bool, error) {
	for range 5 {
		docs, err := j.Documents(kind, host, stream)
		if err != nil {
			return OrchestratorNotice{}, false, err
		}
		for _, d := range docs {
			var n OrchestratorNotice
			if err := json.Unmarshal([]byte(d.Payload), &n); err != nil {
				return n, false, err
			}
			if n.ID != id {
				continue
			}
			if !fn(&n) {
				return n, false, nil
			}
			changed, err := j.Replace(d, n)
			if changed && kind == ownerJournal {
				cacheLayerNotice(stream, &n)
			}
			if err != nil || changed {
				return n, changed, err
			}
			break
		}
	}
	return OrchestratorNotice{}, false, fmt.Errorf("notice %q missing or modified concurrently", id)
}

func pendingLayer(j *layerwire.Journal, kind, host, stream string) ([]OrchestratorNotice, error) {
	all, err := layerNotices(j, kind, host, stream)
	if err != nil {
		return nil, err
	}
	out := []OrchestratorNotice{}
	for _, f := range all {
		if f.n.Status != "queued" {
			continue
		}
		if kind == memberJournal && (f.n.Created.Before(noticeNow().Add(-memberNoticeMaxAge)) || len(out) >= memberNoticeBatch) {
			continue
		}
		out = append(out, f.n)
	}
	return out, nil
}

func ackLayer(j *layerwire.Journal, kind, host, stream string, ids []string) error {
	all, err := layerNotices(j, kind, host, stream)
	if err != nil {
		return err
	}
	for _, f := range all {
		if f.n.Status != "queued" || !slices.Contains(ids, f.n.ID) {
			continue
		}
		target := stream
		if kind == ownerJournal && target == "" {
			target = f.n.Orchestrator
		}
		_, _, err = changeLayerNotice(j, kind, host, target, f.n.ID, markDelivered)
		if err != nil {
			return err
		}
	}
	return nil
}

// PullLayerNotices uses the configured host and member identity, never a
// sender supplied by the remote notice. The namespace is a shared trust domain.
func PullLayerNotices(host string, h Host, q Request) (Response, bool, error) {
	j := layerwire.PeerJournal()
	if j == nil {
		return Response{}, false, nil
	}
	if h.NoticeHost != "" {
		host = h.NoticeHost
	}
	kind, stream := ownerJournal, q.Name
	switch q.Action {
	case "member-notices", "member-notice-ack":
		kind, stream = memberJournal, h.NoticeMember
		if !memberSender(stream) {
			return Response{}, true, fmt.Errorf("configure notice_member for Layer member notices on %s", host)
		}
	case "orchestrator-notices", "orchestrator-notice-ack":
	default:
		return Response{}, true, fmt.Errorf("invalid Layer notice action")
	}
	if host == "" {
		return Response{}, true, fmt.Errorf("missing Layer notice host")
	}
	if strings.HasSuffix(q.Action, "-ack") {
		return Response{}, true, ackLayer(j, kind, host, stream, q.IDs)
	}
	notices, err := pendingLayer(j, kind, host, stream)
	return Response{Notices: notices}, true, err
}
