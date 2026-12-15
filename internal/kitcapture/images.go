package kitcapture

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/hev/kit/internal/blob"
	"github.com/hev/kit/internal/trace"
	"github.com/hev/kit/pkg/kitapi"
)

// Consent is process-local. Never infer permission from old outbox files,
// imports, or the presence of a digest on disk. Offline rows remain durable,
// but queue pressure, restarts and exhausted retries leave media local.
const maxPendingImages = 1024

type imageRef struct{ session, block, hash string }
type imageSync struct {
	since   int64
	store   *blob.Store
	mu      sync.Mutex
	pending map[imageRef]bool
	ready   chan imageRef
}

// EnableImageSync must be called before starting capture or the drainer.
// Run the returned worker alongside the drainer so media cannot stall rows.
func (o *Outbox) EnableImageSync(store *blob.Store) func(context.Context, *kitapi.Client) {
	s := &imageSync{time.Now().UnixMilli(), store, sync.Mutex{}, make(map[imageRef]bool), make(chan imageRef, maxPendingImages)}
	o.images = s
	return s.run
}

func (s *imageSync) remember(rows []trace.BlockRow) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UnixMilli()
	for _, r := range rows {
		if r.End <= s.since || r.End > now || r.ID == "" || r.SessionID == "" {
			continue
		}
		for _, im := range r.Images {
			if len(s.pending) >= maxPendingImages {
				return
			}
			if im.NewlyCaptured() {
				s.pending[imageRef{r.SessionID, r.ID, im.SHA256}] = true
			}
		}
	}
}

// Only a fully acknowledged block batch releases its exact references.
// In particular a metadata-only row cannot cause a local file read.
func (s *imageSync) accepted(kind string, body []byte, count int) {
	if s == nil || kind != KindBlocks || count <= 0 {
		return
	}
	var batch struct {
		Rows []struct {
			ID      string       `json:"id"`
			Session string       `json:"session_id"`
			Images  trace.Images `json:"images"`
		} `json:"rows"`
	}
	if json.Unmarshal(body, &batch) != nil || len(batch.Rows) != count {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range batch.Rows {
		for _, im := range r.Images {
			ref := imageRef{r.Session, r.ID, im.SHA256}
			if im.Stored() && s.pending[ref] {
				delete(s.pending, ref)
				select {
				case s.ready <- ref:
				default:
				}
			}
		}
	}
}

func (s *imageSync) run(ctx context.Context, c *kitapi.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case ref := <-s.ready:
			data, _, err := s.store.Get(ref.hash)
			if err == nil {
				_ = c.PutTraceImage(ctx, ref.session, ref.block, ref.hash, data)
			}
		}
	}
}
