package hygiene

import (
	"os"
	"path/filepath"
	"testing"
)

// Runner.Run prunes mirrored terminal runs under dispatch.Root(). Tests that
// set no HOME or HEV_ORDERS_DIR of their own must never reach the operator's
// run store, so the whole package starts from an empty temporary home.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "kit-hygiene-tests-")
	if err != nil {
		panic(err)
	}
	for key, value := range map[string]string{
		"HOME":           dir,
		"USERPROFILE":    dir,
		"HEV_ORDERS_DIR": filepath.Join(dir, "orders"),
	} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}
