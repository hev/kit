package codesearch

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCountersBoundSessionsAndExcludeRawIdentity(t *testing.T) {
	d := t.TempDir()
	for i := 0; i < 70; i++ {
		Record(d, fmt.Sprintf("private-session-%d", i), Counters{Invocations: 1, Searches: 1})
	}
	b, e := os.ReadFile(filepath.Join(d, "usage.json"))
	if e != nil {
		t.Fatal(e)
	}
	if strings.Contains(string(b), "private-session") {
		t.Fatal("identity leak")
	}
	var rows map[string]Counters
	if json.Unmarshal(b, &rows) != nil || len(rows) != 64 {
		t.Fatal("unbounded counters")
	}
	if boundedAdd(1<<53-2, 100) != 1<<53-1 {
		t.Fatal("counter overflow")
	}
}
