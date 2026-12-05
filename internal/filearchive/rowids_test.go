package filearchive

import (
	"reflect"
	"testing"

	"github.com/hev/kit/internal/layer"
	"github.com/hev/kit/internal/trace"
)

// Rule: RowSessionIDs names every id a chunk or block file holds rows for,
// including "" (sessionless chunks), hashed ids and ids with no session
// row; ChunkRowsOf reads one id exactly, never a prefix match.
func TestRowSessionIDsAndChunkRowsOf(t *testing.T) {
	s, err := Open(t.TempDir(), "hev-traces")
	if err != nil {
		t.Fatal(err)
	}
	hashed := "Mixed Case/needs hashing"
	if _, err := s.Write([]layer.Row{
		{ID: "o1", Text: "orphan"},
		{ID: "a1", SessionID: "abc", Text: "a", Seq: 2},
		{ID: "a0", SessionID: "abc", Text: "a", Seq: 1},
		{ID: "b1", SessionID: "abcd", Text: "b"},
		{ID: "h1", SessionID: hashed, Text: "h"},
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.WriteBlocks([]trace.BlockRow{{ID: "k1", SessionID: "blocks-only", Seq: 1}}); err != nil {
		t.Fatal(err)
	}
	ids, err := s.RowSessionIDs()
	want := []string{"", hashed, "abc", "abcd", "blocks-only"}
	if err != nil || !reflect.DeepEqual(ids, want) {
		t.Fatalf("RowSessionIDs = %q, %v; want %q", ids, err, want)
	}
	rows, err := s.ChunkRowsOf("abc")
	if err != nil || len(rows) != 2 || rows[0].ID != "a0" || rows[1].ID != "a1" {
		t.Fatalf("ChunkRowsOf(abc) = %+v, %v; want a0, a1 and not abcd", rows, err)
	}
	if rows, _ := s.ChunkRowsOf(""); len(rows) != 1 || rows[0].ID != "o1" {
		t.Fatalf("ChunkRowsOf(\"\") = %+v", rows)
	}
	if rows, _ := s.ChunkRowsOf(hashed); len(rows) != 1 || rows[0].ID != "h1" {
		t.Fatalf("ChunkRowsOf(hashed) = %+v", rows)
	}
	if rows, _ := s.ChunkRowsOf("missing"); len(rows) != 0 {
		t.Fatalf("ChunkRowsOf(missing) = %+v", rows)
	}
}
