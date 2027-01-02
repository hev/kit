package peers

import "github.com/hev/kit/internal/platformops"

// Store is the journal boundary for messages, receipts and chat history.
// FileStore serializes transactions locally. LayerStore uses conditional inserts.
type Store interface {
	Rows(path string) ([]Message, error)
	Append(path string, record any) error
	Lock(path string) (func(), error)
}

type FileStore struct{}

func (FileStore) Rows(path string) ([]Message, error)  { return rows(path) }
func (FileStore) Append(path string, record any) error { return appendRow(path, record) }
func (FileStore) Lock(path string) (func(), error)     { return platformops.LockPath(path, false) }
func (e *Engine) store() Store {
	if e.Storage != nil {
		return e.Storage
	}
	return FileStore{}
}
