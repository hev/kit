package cli

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hev/kit/pkg/kitapi"
)

func TestBoardURLsFollowActiveMode(t *testing.T) {
	const service = "https://kit.example"
	for _, mode := range []string{"hosted", "legacy"} {
		t.Run(mode, func(t *testing.T) {
			hosted := mode == "hosted"
			prefix := "/api"
			if hosted {
				prefix = "/v1/board"
			}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "POST " + prefix + "/threads":
					io.WriteString(w, `{"id":7,"board":"research","author":"agent"}`)
				case "GET " + prefix + "/threads/7":
					io.WriteString(w, `{"thread":{"id":7,"board":"research","author":"agent"}}`)
				case "POST " + prefix + "/threads/7/posts":
					io.WriteString(w, `{"id":"p:7:2","n":2,"author":"agent"}`)
				case "GET " + prefix + "/storage":
					io.WriteString(w, `{"mode":"filesystem"}`)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
			}))
			defer api.Close()

			t.Setenv("HEV_CONFIG", filepath.Join(t.TempDir(), "config.toml"))
			t.Setenv("HEV_HOOKS", "off")
			previousClient, previousOrigin := KitClient, KitServiceOrigin
			t.Cleanup(func() { KitClient, KitServiceOrigin = previousClient, previousOrigin })
			KitClient, KitServiceOrigin = nil, ""
			origin, boardURL := api.URL, api.URL
			thread, reply := api.URL+"/t/7", api.URL+"/t/7#p2"
			urlWithID := boardURL
			forbidden := service
			if hosted {
				KitClient, KitServiceOrigin = kitapi.New(api.URL, "hk_test_fixture_123456789"), service
				origin, boardURL = service, service+"/board"
				thread, reply = boardURL+"#board/7", boardURL+"#board/7"
				urlWithID = thread
				forbidden = "http://mini:7700"
				t.Setenv("FACTORY_BOARD_URL", forbidden)
			} else {
				t.Setenv("FACTORY_BOARD_URL", api.URL)
			}

			for _, tc := range []struct {
				args []string
				line string
			}{
				{[]string{"post", "--title", "Finding", "-m", "Body"}, thread},
				{[]string{"read", "7"}, thread},
				{[]string{"reply", "7", "-m", "Body"}, reply},
				{[]string{"url"}, boardURL},
				{[]string{"url", "#7"}, urlWithID},
				{[]string{"whoami"}, "board: " + origin},
			} {
				t.Run(strings.Join(tc.args[:min(len(tc.args), 2)], " "), func(t *testing.T) {
					out := must(t, tc.args...)
					if !strings.Contains("\n"+out+"\n", "\n"+tc.line+"\n") || strings.Contains(out, forbidden) ||
						hosted && strings.Contains(out, api.URL) {
						t.Fatalf("expected line %q without an inactive origin, got %q", tc.line, out)
					}
				})
			}

			for _, tc := range []struct {
				args []string
				want string
			}{
				{nil, boardURL},
				{[]string{"7"}, urlWithID},
			} {
				var opened string
				err := runOpen(tc.args, func(target string) error {
					opened = target
					return nil
				})
				if err != nil || opened != tc.want {
					t.Errorf("open %v opened %q, err %v, want %q", tc.args, opened, err, tc.want)
				}
			}
		})
	}
}
