package foh

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
)

// maxContextLength bounds a catalog's context_length so a bad entry cannot
// make the context meter meaningless.
const maxContextLength = 100_000_000

// modelAlias strips a scope/<name>/ prefix so prices and context windows are
// looked up by the bare alias the gateway advertises.
func modelAlias(model string) string {
	if strings.HasPrefix(model, scopedModelPrefix) {
		if i := strings.LastIndexByte(model, '/'); i >= 0 {
			return model[i+1:]
		}
	}
	return model
}

// contextLength is the model's context window: the gateway catalog's
// context_length when it advertises one, else the built-in table, else 0.
func (m *TUI) contextLength(model string) int {
	alias := modelAlias(model)
	if entry, ok := m.catalog[alias]; ok && entry.ContextLength > 0 && entry.ContextLength <= maxContextLength {
		return entry.ContextLength
	}
	return contextWindows[alias]
}

// sessionMeter accumulates the estimated cost of the session and remembers
// the last request's prompt size for the context meter.
type sessionMeter struct {
	usd        float64
	priced     int // requests with a known price
	unpriced   int // requests whose model has no known price
	lastModel  string
	lastPrompt int
}

func (m *TUI) recordUsage(model string, u Usage) {
	if model == "" {
		model = m.opts.Agent.Model()
	}
	m.meter.lastModel = model
	m.meter.lastPrompt = u.PromptTokens
	if price, ok := gatewayPrice(modelAlias(model)); ok {
		m.meter.usd += price.usd(u)
		m.meter.priced++
		return
	}
	m.meter.unpriced++
}

// formatUSD renders an estimate, marked with ~, without ever printing
// $0.000 for a cost that is merely small.
func formatUSD(usd float64) string {
	switch {
	case usd < 0.001:
		return "<$0.001"
	case usd < 1:
		return fmt.Sprintf("~$%.3f", usd)
	default:
		return fmt.Sprintf("~$%.2f", usd)
	}
}

// usageSummary is the status bar's estimate: session cost and how full the
// context window was on the last request. Each item is omitted when its
// input is unknown. A "+" marks a cost that leaves out unpriced requests.
func (m *TUI) usageSummary() string {
	var parts []string
	if m.meter.priced > 0 {
		s := formatUSD(m.meter.usd)
		if m.meter.unpriced > 0 {
			s += "+"
		}
		parts = append(parts, s)
	}
	if pct, ok := m.contextPercent(); ok {
		parts = append(parts, contextLabel(pct))
	}
	return strings.Join(parts, " · ")
}

// contextPercent is how full the context window was on the last request,
// and false when the prompt size or the window is unknown.
func (m *TUI) contextPercent() (float64, bool) {
	n := m.contextLength(m.meter.lastModel)
	if n <= 0 || m.meter.lastPrompt <= 0 {
		return 0, false
	}
	return math.Min(100*float64(m.meter.lastPrompt)/float64(n), 999), true
}

func contextLabel(pct float64) string {
	if pct < 1 {
		return "<1% context"
	}
	return fmt.Sprintf("%.0f%% context", pct)
}

// modelCatalogLoader fetches the catalog for the active provider. The model
// picker and the status bar's price/context lookup share it.
func modelCatalogLoader(provider Provider, model string) func(context.Context) ([]GatewayModel, error) {
	return func(ctx context.Context) ([]GatewayModel, error) {
		switch p := provider.(type) {
		case *LocalClient:
			return p.Models(ctx)
		case *providerRouter:
			local, localErr := p.local.Models(ctx)
			hostedModel := model
			if strings.HasPrefix(model, LocalModelPrefix) {
				hostedModel = p.hostedSelection()
			}
			hosted, hostedErr := modelCatalogLoader(p.hosted, hostedModel)(ctx)
			if len(local)+len(hosted) > 0 {
				return append(hosted, local...), nil
			}
			return nil, errors.Join(localErr, hostedErr)
		case *Client:
			return p.Models(ctx)
		case *scopedInference:
			scope, _, err := p.scope(model)
			if err != nil {
				return nil, err
			}
			client, err := p.client(ctx, scope)
			if err != nil {
				return nil, err
			}
			return client.Models(ctx)
		default:
			return defaultGatewayModels(), nil
		}
	}
}

type catalogMsg struct{ models []GatewayModel }

// fetchCatalog loads price and context metadata in the background; failures
// leave the catalog empty and the meter omits what it cannot know.
func (m *TUI) fetchCatalog() tea.Cmd {
	load := modelCatalogLoader(m.opts.Agent.Provider, m.opts.Agent.Model())
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		models, _ := load(ctx)
		return catalogMsg{models: models}
	}
}

// setCatalog indexes catalog entries by alias, bounded by the catalog size cap.
func (m *TUI) setCatalog(models []GatewayModel) {
	if len(models) == 0 {
		return
	}
	const maxEntries = 512
	catalog := make(map[string]GatewayModel, min(len(models), maxEntries))
	for _, model := range models {
		if len(catalog) >= maxEntries {
			break
		}
		catalog[model.ID] = model
	}
	m.catalog = catalog
}
