package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Rule: `hev peers hosts` configures endpoints from files or stdin, and no
// subcommand output or error carries the token or the grant credential.
func TestPeersHostsNeverPrintsSecrets(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("HEV_CONFIG", filepath.Join(dir, ".hev", "config.toml"))
	token := "listener-token-0123456789abcdefghijkl"
	grant := "hevg_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA"
	tokFile := filepath.Join(dir, "tok")
	os.WriteFile(tokFile, []byte(token+"\n"), 0600)
	run := func(stdin string, args ...string) (string, error) {
		c := newPeersHostsCommand()
		var out bytes.Buffer
		c.SetArgs(args)
		c.SetIn(strings.NewReader(stdin))
		c.SetOut(&out)
		c.SetErr(&out)
		err := c.Execute()
		if err != nil {
			out.WriteString(err.Error())
		}
		return out.String(), err
	}
	steps := [][]string{
		{"", "set", "oven", "--url", "http://127.0.0.1:1", "--token-file", tokFile},
		{grant + "\n", "set", "oven", "--grant-file", "-"},
		{"", "ls"},
		{"", "ls", "--json"},
		{"", "check", "oven"},
		{"", "check", "--json"},
		{"not a grant\n", "set", "oven", "--grant-file", "-"},
		{"", "set", "oven", "--token-file", "-", "--grant-file", "-"},
	}
	for _, s := range steps {
		out, _ := run(s[0], s[1:]...)
		if strings.Contains(out, token) || strings.Contains(out, grant) {
			t.Fatalf("%v printed a secret: %s", s[1:], out)
		}
	}
	if out, err := run("", "ls"); err != nil || !strings.Contains(out, "oven") || !strings.Contains(out, "grant") {
		t.Fatal(out, err)
	}
	if out, err := run("", "check", "oven"); err == nil || !strings.Contains(out, "not falling back to ssh") {
		t.Fatal("check of a refused endpoint passed:", out)
	}
	if _, err := run("", "rm", "oven"); err != nil {
		t.Fatal(err)
	}
	if out, _ := run("", "ls"); strings.Contains(out, "oven") {
		t.Fatal("removed endpoint listed:", out)
	}
}
