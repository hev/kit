package layerwire

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hev/kit/internal/layerenv"
)

func TestPeerJournalSelection(t *testing.T) {
	for _, name := range []string{"LAYER_API_KEY", "LAYER_API_KEY_OP_REF", "LAYER_ENDPOINT", "LAYER_NAMESPACE", "HEVLAYER_API_KEY", "HEVLAYER_API_KEY_REF", "HEVLAYER_API_KEY_OP_REF", "HEVLAYER_ENDPOINT", "HEVLAYER_NAMESPACE"} {
		t.Setenv(name, "")
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	t.Setenv("HEV_CONFIG", path)
	if PeerJournal() != nil {
		t.Fatal("expected offline store")
	}
	for _, tc := range []struct {
		config, namespace string
		offline, invalid  bool
	}{
		{"[peers]\nstore='layer'", "", false, true},
		{"[layer]\nendpoint='http://localhost'", "", true, false},
		{"[layer]\nendpoint='http://localhost'\napi_key='test-key'\nnamespace='work'", "work-peers", false, false},
		{"[layer]\nendpoint='http://localhost'\n[peers]\nstore='layer'\nnamespace='shared'", "shared", false, false},
		{"[layer]\nendpoint='http://localhost'\n[peers]\nstore='file'", "", true, false},
	} {
		if err := os.WriteFile(path, []byte(tc.config), 0600); err != nil {
			t.Fatal(err)
		}
		j := PeerJournal()
		if (j == nil) != tc.offline || j != nil && (j.Namespace != tc.namespace || (j.Err != nil) != tc.invalid) {
			t.Fatalf("unexpected store for %s", tc.config)
		}
	}
}

func TestPeerJournalHostedRef(t *testing.T) {
	t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
	t.Setenv("HEVLAYER_ENDPOINT", "")
	t.Setenv("LAYER_ENDPOINT", "")
	t.Setenv("HEVLAYER_API_KEY", "")
	t.Setenv("LAYER_API_KEY", "")
	t.Setenv("HEVLAYER_API_KEY_REF", "invalid-reference")
	if j := PeerJournal(); j == nil || j.Endpoint != layerenv.HostedEndpoint || j.Err == nil {
		t.Fatal("expected hosted Layer with reference error")
	}
}
