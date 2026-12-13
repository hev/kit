package codesearch

import (
	"encoding/json"
	"os"
	"testing"
)

func TestPinnedContractKeepsResultProvenanceAndFullManifest(t *testing.T) {
	b, e := os.ReadFile("testdata/v1/search.response.json")
	if e != nil {
		t.Fatal(e)
	}
	var r Results
	if json.Unmarshal(b, &r) != nil || r.Version != 1 || len(r.Results) != 1 || len(r.Results[0].Versions) != 1 || r.Results[0].Versions[0].RepoID != "repo-demo" {
		t.Fatal("result contract drift")
	}
	b, e = os.ReadFile("testdata/v1/snapshot.request.json")
	if e != nil {
		t.Fatal(e)
	}
	var req struct {
		Version  int
		Complete bool
		Files    []File
	}
	if json.Unmarshal(b, &req) != nil || !req.Complete || len(req.Files) != 1 || req.Files[0].SHA256 != digest([]byte(req.Files[0].Content)) || !req.Files[0].Dirty {
		t.Fatal("snapshot contract drift")
	}
}
