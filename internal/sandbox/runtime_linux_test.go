//go:build linux

package sandbox

import (
	"bytes"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestRuleSparseSnapshotPreservesContents(t *testing.T) {
	dir := t.TempDir()
	src, dst := filepath.Join(dir, "source"), filepath.Join(dir, "copy")
	data := make([]byte, 3<<20)
	copy(data[1<<20:], []byte("nonzero guest page"))
	if e := os.WriteFile(src, data, 0600); e != nil {
		t.Fatal(e)
	}
	if e := sparseCopy(src, dst); e != nil {
		t.Fatal(e)
	}
	got, e := os.ReadFile(dst)
	if e != nil || !bytes.Equal(got, data) {
		t.Fatal("snapshot bytes changed", e)
	}
	if e := sparseCopy(filepath.Join(dir, "absent"), filepath.Join(dir, "refused")); e == nil {
		t.Fatal("missing capture accepted")
	}
}
func TestRulePruneKeepsCurrentAndLeased(t *testing.T) {
	s := Store{t.TempDir()}
	m := Manifest{Profile: "default", Size: "standard"}
	a, e := s.Publish(m, func(string) error { return nil })
	if e != nil {
		t.Fatal(e)
	}
	b, e := s.Publish(m, func(string) error { return nil })
	if e != nil {
		t.Fatal(e)
	}
	unmanaged := filepath.Join(filepath.Dir(a), "sbx-unmanaged")
	os.Mkdir(unmanaged, 0700)
	old := time.Now().Add(-2 * time.Hour)
	os.Chtimes(unmanaged, old, old)
	os.Chtimes(a, old, old)
	os.Chtimes(b, old, old)
	lease, e := os.OpenFile(filepath.Join(a, ".lease"), os.O_CREATE|os.O_RDWR, 0600)
	if e != nil {
		t.Fatal(e)
	}
	defer lease.Close()
	if e = syscall.Flock(int(lease.Fd()), syscall.LOCK_SH); e != nil {
		t.Fatal(e)
	}
	os.Chtimes(a, old, old)
	n, e := s.Prune()
	if e != nil || n != 0 {
		t.Fatal("leased or current generation removed", n, e)
	}
	syscall.Flock(int(lease.Fd()), syscall.LOCK_UN)
	n, e = s.Prune()
	if e != nil || n != 1 {
		t.Fatal("unreferenced generation not pruned", n, e)
	}
	if _, e := os.Stat(unmanaged); e != nil {
		t.Fatal("unmanaged host folder was pruned")
	}
	if _, e = os.Stat(b); e != nil {
		t.Fatal("current removed")
	}
}
func TestRuleEgressPublicBoundary(t *testing.T) {
	for _, good := range []string{"8.8.8.8", "2606:4700:4700::1111"} {
		if !publicIP(net.ParseIP(good)) {
			t.Fatal("public endpoint rejected")
		}
	}
	for _, bad := range []string{"127.0.0.1", "10.0.0.1", "172.16.1.1", "192.168.1.1", "169.254.169.254", "::1", "fe80::1", "::ffff:127.0.0.1", "0.0.0.0", "100.64.0.1", "192.0.2.1", "64:ff9b::7f00:1"} {
		if publicIP(net.ParseIP(bad)) {
			t.Fatal("private endpoint accepted", bad)
		}
	}
}
