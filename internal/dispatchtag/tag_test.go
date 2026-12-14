package dispatchtag_test

import (
	"fmt"
	"github.com/hev/kit/internal/dispatchtag"
	"github.com/hev/kit/internal/evidence"
	"testing"
)

func TestWithWorkerTagPreservesUserTagsAndLimits(t *testing.T) {
	t.Setenv("HEV_RUN", "sample")
	t.Setenv("HEV_DISPATCH_TAG", "map-42")
	var tags []string
	for i := range evidence.MaxTags {
		tags = append(tags, fmt.Sprintf("manual-%d", i))
	}
	if _, err := evidence.NormalizeTags(dispatchtag.WithWorkerTag(tags)); err == nil {
		t.Fatal("silently dropped a tag at capacity")
	}
	tags[0] = "MAP-42"
	if got, err := evidence.NormalizeTags(dispatchtag.WithWorkerTag(tags)); err != nil || len(got) != len(tags) || got[0] != "map-42" {
		t.Fatal(got, err)
	}
	t.Setenv("HEV_DISPATCH_TAG", "/invalid")
	if len(dispatchtag.WithWorkerTag(nil)) != 0 {
		t.Fatal("invalid tag propagated")
	}
}
