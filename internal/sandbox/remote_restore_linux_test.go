//go:build linux

package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// This subprocess implements only the Firecracker/guest protocol exercised by
// Restore. Each instance owns sockets in its parent's private runtime directory.
func TestRemoteRestoreVMHelper(t *testing.T) {
	if len(os.Args) < 3 || os.Args[len(os.Args)-2] != "--api-sock" {
		return
	}
	guest, e := net.Listen("unix", "vsock.sock")
	if e != nil {
		t.Fatal(e)
	}
	defer guest.Close()
	go func() {
		for {
			c, e := guest.Accept()
			if e != nil {
				return
			}
			go func(c net.Conn) {
				defer c.Close()
				c.SetDeadline(time.Now().Add(10 * time.Second))
				r := bufio.NewReader(c)
				if _, e := r.ReadString('\n'); e != nil {
					return
				}
				fmt.Fprintln(c, "OK 5000")
				var req map[string]any
				if json.NewDecoder(r).Decode(&req) == nil {
					fmt.Fprintln(c, `{"result":{}}`)
				}
			}(c)
		}
	}()
	api, e := net.Listen("unix", "api.sock")
	if e != nil {
		t.Fatal(e)
	}
	defer api.Close()
	server := http.Server{ReadHeaderTimeout: time.Second, ReadTimeout: time.Second, WriteTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) })}
	if e = server.Serve(api); e != nil {
		t.Fatal(e)
	}
}

func TestRemoteRuleConcurrentRestoresPullOnceAndActivate(t *testing.T) {
	x, r, m := syncFixture(t)
	exe, e := os.Executable()
	if e != nil {
		t.Fatal(e)
	}
	p, _ := x.Store.exact(r)
	// exec replaces the shell, so teardown kills/reaps exactly the owned helper.
	script := "#!/bin/sh\nexec '" + strings.ReplaceAll(exe, "'", "'\\''") + "' -test.run=^TestRemoteRestoreVMHelper$ -- \"$@\"\n"
	if e = os.WriteFile(filepath.Join(p, "firecracker"), []byte(script), 0700); e != nil {
		t.Fatal(e)
	}
	if e = x.Push(context.Background(), r); e != nil {
		t.Fatal(e)
	}
	x.Store = Store{t.TempDir()}
	m.gets = map[string]int{}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	recipe := Defaults()
	recipe.Network = "none"
	var wg sync.WaitGroup
	for range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			v, _, e := x.Store.restoreWithSync(ctx, "", "", "default", recipe, x)
			if e != nil {
				t.Error(e)
				return
			}
			if e = v.Close(); e != nil {
				t.Error(e)
			}
		}()
	}
	wg.Wait()
	for k, n := range m.gets {
		if n != 1 {
			t.Fatalf("%s fetched %d times", k, n)
		}
	}
	if len(m.gets) != 6 {
		t.Fatal("restore did not fetch exactly one complete bundle")
	}
	if active := activeList(x.Store); len(active) != 0 {
		t.Fatal("restore runtime leaked")
	}
}
