package dispatch

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLocalMetrics(t *testing.T) {
	orchHome(t)
	cfg := filepath.Join(t.TempDir(), "dispatch.toml")
	t.Setenv("HEV_DISPATCH_CONFIG", cfg)
	if err := os.WriteFile(cfg, []byte("cap=7\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"busy", "failed", "imported", "remote", ".queue"} {
		dir := filepath.Join(Root(), name)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		if name == ".queue" {
			if err := WriteJSON(queuePath("queued"), queueEntry{}); err != nil {
				t.Fatal(err)
			}
			continue
		}
		m := Meta{Imported: name == "imported"}
		m.Name = name
		if name == "remote" {
			m.Forward = &Host{}
		}
		if err := WriteJSON(filepath.Join(dir, "meta.json"), m); err != nil {
			t.Fatal(err)
		}
		if name == "busy" {
			if err := writeProcessRecord(filepath.Join(dir, "supervisor.json"), os.Getpid()); err != nil {
				t.Fatal(err)
			}
		}
		if err := WriteJSON(filepath.Join(dir, "result.json"), Result{ExitCode: 1}); err != nil {
			t.Fatal(err)
		}
	}
	s := LocalMetrics(t.Context())
	if s.Queued == nil || *s.Queued != 1 || s.Capacity == nil || *s.Capacity != 7 || s.Running == nil || *s.Running != 1 || s.Failed == nil || *s.Failed != 1 {
		t.Fatalf("bad local counts %+v", s)
	}
	if err := os.WriteFile(filepath.Join(Root(), "failed", "result.json"), []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if LocalMetrics(t.Context()).Failed != nil {
		t.Fatal("accepted missing exit code")
	}
}
