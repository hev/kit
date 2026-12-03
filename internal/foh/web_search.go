package foh

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

const webSearchName = "web_search"

func scrubWebSearchRequest(req WebSearchRequest, secrets ...string) WebSearchRequest {
	req.Query = Scrub(req.Query, secrets...)
	req.IncludeDomains = slices.Clone(req.IncludeDomains)
	req.ExcludeDomains = slices.Clone(req.ExcludeDomains)
	for _, domains := range [][]string{req.IncludeDomains, req.ExcludeDomains} {
		for i, domain := range domains {
			domains[i] = Scrub(domain, secrets...)
		}
	}
	return req
}

func (t *Toolset) webSearchTool(search func(context.Context, WebSearchRequest) (WebSearchResponse, error)) Tool {
	return Tool{
		Spec: FunctionSpec{
			Name:        webSearchName,
			Description: "Search the live web for current information and documentation.",
			Parameters:  schema(`{"type":"object","properties":{"query":{"type":"string"},"num_results":{"type":"integer","minimum":1,"maximum":10,"default":5},"include_domains":{"type":"array","items":{"type":"string"}},"exclude_domains":{"type":"array","items":{"type":"string"}}},"required":["query"],"additionalProperties":false}`),
		},
		Run: func(ctx context.Context, raw json.RawMessage) ToolResult {
			var args struct {
				WebSearchRequest
				Count json.RawMessage `json:"num_results"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return errResult("invalid web search arguments")
			}
			req := args.WebSearchRequest
			req.Query = strings.TrimSpace(req.Query)
			if req.Query == "" {
				return errResult("web search requires a non-empty query")
			}
			req.NumResults = 5
			if args.Count != nil {
				req.NumResults = 0
				if err := json.Unmarshal(args.Count, &req.NumResults); err != nil || req.NumResults < 1 || req.NumResults > 10 {
					return errResult("web search num_results must be an integer from 1 to 10")
				}
			}

			req = scrubWebSearchRequest(req, t.secrets()...)
			res, err := search(ctx, req)
			if err != nil {
				return errResult("%s", err)
			}
			return formatWebSearch(req, res, t.secrets())
		},
	}
}

func formatWebSearch(req WebSearchRequest, res WebSearchResponse, secrets []string) ToolResult {
	line := func(s string) string {
		return strings.Join(strings.Fields(Scrub(ansi.Strip(s), secrets...)), " ")
	}
	summary := fmt.Sprintf("%d results for %s", len(res.Results), truncateLine(line(req.Query), 120))
	card := &Card{Tool: webSearchName, Summary: summary, OK: true}
	var output, body strings.Builder
	fmt.Fprintf(&output, "## %s\n", summary)
	for i, item := range res.Results {
		title, link := line(item.Title), line(item.URL)
		if title == "" {
			title = link
		}
		title = truncateLine(title, 240)
		fmt.Fprintf(&output, "\n%d. **%s**\n   %s\n", i+1, title, link)
		if date := line(item.PublishedDate); date != "" {
			fmt.Fprintf(&output, "   Published %s\n", truncateLine(date, 80))
		}
		if snippet := line(item.Text); snippet != "" {
			fmt.Fprintf(&output, "   %s\n", truncateLine(snippet, 1200))
		}
		fmt.Fprintf(&body, "%d. %s\n   %s\n", i+1, truncateLine(title, 100), truncateLine(link, 120))
	}
	card.Body = strings.TrimSpace(body.String())
	return ToolResult{Content: output.String(), Card: card}
}
