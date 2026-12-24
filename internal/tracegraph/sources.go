package tracegraph

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Origins are caller trust decisions, never read from graph metadata or cloud config.
type Origins struct {
	Dashboard string
	Board     string
}

func (o Origins) Validate() error {
	for _, origin := range []string{o.Dashboard, o.Board} {
		if origin == "" {
			continue
		}
		u, err := url.Parse(origin)
		if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || (u.Path != "" && u.Path != "/") || u.RawPath != "" || strings.ContainsAny(origin, "?#\\ \t\r\n") {
			return errors.New("source origin must be an HTTP(S) origin without credentials, path, query or fragment")
		}
		if strings.HasSuffix(u.Host, ":") {
			return errors.New("source origin has invalid port")
		}
		if port := u.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return errors.New("source origin has invalid port")
			}
		}
		ip := net.ParseIP(u.Hostname())
		if u.Scheme != "https" && !(u.Scheme == "http" && (u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))) {
			return errors.New("source origin requires HTTPS except on loopback")
		}
	}
	return nil
}

type SourceLink struct {
	Kind           string   `json:"kind"`
	Label          string   `json:"label"`
	SessionID      string   `json:"session_id,omitempty"`
	SourceRevision string   `json:"source_revision,omitempty"`
	URL            string   `json:"url,omitempty"`
	Argv           []string `json:"argv"`
}

func (r Record) sourceLinks(o Origins) []SourceLink {
	transcript := func(name, session, revision string) SourceLink {
		s := SourceLink{Kind: "transcript", Label: name, SessionID: session, SourceRevision: revision, Argv: []string{"hev", "traces", "show", session, "--namespace", r.SourceNamespace}}
		if o.Dashboard != "" {
			// Match the hosted transcript route; IDs are values, never URL paths.
			encoded := strings.ReplaceAll(url.QueryEscape(session), "+", "%20")
			s.URL = strings.TrimRight(o.Dashboard, "/") + "/?session=" + encoded + "&view=dashboard#transcript"
		}
		return s
	}
	name := "Transcript"
	if r.Kind == "order" {
		name = "First attempt transcript"
	}
	if r.Kind == "evidence" {
		name = "Historical source fallback (possibly implementation; not reviewer proof)"
	}
	if r.BoardID > 0 {
		name = "Citing session"
	}
	sources := []SourceLink{transcript(name, r.SessionID, r.SourceRevision)}
	if r.BoardID > 0 {
		board := SourceLink{Kind: "board_thread", Label: "Board thread", Argv: []string{"hev", "board", "show", fmt.Sprint(r.BoardID)}}
		if o.Board != "" {
			board.URL = strings.TrimRight(o.Board, "/") + "/t/" + fmt.Sprint(r.BoardID)
		}
		sources = append(sources, board)
	}
	for _, a := range r.Attempts {
		sources = append(sources, transcript(fmt.Sprintf("Attempt %d transcript", a.Number), a.SessionID, a.SourceRevision))
	}
	return sources
}

// AddSourceLinks adds local presentation only. It never fetches a dashboard.
func (r *Result) AddSourceLinks(o Origins) error {
	if err := o.Validate(); err != nil {
		return err
	}
	for i := range r.Documents {
		r.Documents[i].SourceLinks = r.Documents[i].Record.sourceLinks(o)
		if r.Documents[i].Record.Kind == "evidence" {
			r.Documents[i].NavigationNotice = "Reviewer proof unavailable: no revision-matched local citation overlay. Historical source may be an implementation session."
		}
	}
	return nil
}
