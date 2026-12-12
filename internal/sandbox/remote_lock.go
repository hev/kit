package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"time"
)

func (s Store) remoteLock(ctx context.Context, r SnapshotRef) (func(), error) {
	if os.MkdirAll(s.Dir, 0700) != nil {
		return nil, errors.New("sandbox: cannot create remote lock store")
	}
	sum := sha256.Sum256([]byte(r.key()))
	f, e := os.OpenFile(filepath.Join(s.Dir, ".remote-"+hex.EncodeToString(sum[:])+".lock"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		return nil, errors.New("sandbox: cannot open remote snapshot lock")
	}
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if ctx.Err() != nil {
			f.Close()
			return nil, errors.New("sandbox: remote lock deadline")
		}
		ok, e := tryRemoteLock(f)
		if e != nil {
			f.Close()
			return nil, errors.New("sandbox: remote lock failed")
		}
		if ok {
			return func() { f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, errors.New("sandbox: remote lock deadline")
		case <-ticker.C:
		}
	}
}
