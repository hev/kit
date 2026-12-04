package foh

import (
	"strings"
	"sync"
	"time"

	"github.com/hev/kit/internal/cost"
)

// The status bar's price estimate mirrors how the inference gateway bills a
// request: hev/kit-cloud team/src/pricing.js (inferencePricing and
// inferenceCostNanos) and dashboard/internal/controlplane/inference_metering.go.
// Keep this file in sync with them. It is the only place the TUI prices
// tokens.
//
//   - hev core tiers bill at the gateway's core defaults, which already
//     include the markup (KIT_PRICE_CENTS_PER_M_*_TOKENS: 100/3/300 cents per
//     million input/cached/output; cache writes at the input rate; margin 0).
//   - Curated Bedrock aliases bill at the Bedrock Standard tier rates plus
//     KIT_BEDROCK_GATEWAY_MARGIN_BPS (default 1500 = 15%), applied once to
//     the request total, with long-context rates when the prompt exceeds
//     272,000 tokens.
//   - Anything else is unpriced and the status bar omits the cost.
//
// The gateway reads every rate from its environment, so this is an estimate.

// tokenRates are USD per million tokens.
type tokenRates struct {
	Input, CachedInput, CacheWrite, Output float64
}

type aliasPrice struct {
	Standard  tokenRates
	Long      *tokenRates // curated models only; selects cache-write billing too
	MarginBps int
}

// gatewayLongContext mirrors pricing.js longContextThreshold.
const gatewayLongContext = 272_000

// coreDefaults mirrors pricing.js KIT_PRICE defaults (cents per M / 100).
var coreDefaults = tokenRates{Input: 1.00, CachedInput: 0.03, CacheWrite: 1.00, Output: 3.00}

// curatedMarginBps mirrors KIT_BEDROCK_GATEWAY_MARGIN_BPS's default.
const curatedMarginBps = 1500

// curatedRates maps the gateway's curated Bedrock aliases (kit-cloud
// dashboard/internal/inference/bedrock.go curatedModels) to their row in the
// embedded prices.toml. Those rows are the providers' list prices, which
// Bedrock's Standard tier matches for these models (including the
// 2026-10-07 Sonnet 5.5 cache-read cut). No row needed adding.
var curatedRates = map[string]string{
	"claude-opus-5.5":   "claude-opus-5-5",
	"claude-sonnet-5.5": "claude-sonnet-5-5",
	"gpt-6-sol":         "gpt-6-sol",
	"gpt-6-astra":       "gpt-6-astra",
	"gpt-6.2-astra":     "gpt-6.2-astra",
}

// contextWindows are input context windows in tokens, for the context meter.
// A gateway catalog context_length overrides them. Source: OpenRouter
// /api/v1/models max_input_tokens, 2026-12-04. hev core tiers are not listed
// anywhere public, so their meter is omitted until the catalog carries it.
var contextWindows = map[string]int{
	"claude-opus-5.5":   1_000_000,
	"claude-sonnet-5.5": 1_000_000,
	"gpt-6.2-astra":     1_050_000,
}

// isCoreAlias reports whether alias is an hev core tier (hev-core,
// hev-core-summarize, hev-core-mantle/outer/inner and their versioned ids).
func isCoreAlias(alias string) bool {
	return alias == "hev-core" || strings.HasPrefix(alias, "hev-core-")
}

var (
	curatedOnce   sync.Once
	curatedPrices map[string]aliasPrice
)

func loadCuratedPrices() map[string]aliasPrice {
	curatedOnce.Do(func() {
		curatedPrices = map[string]aliasPrice{}
		rates, err := cost.DefaultRates()
		if err != nil {
			return
		}
		today := time.Now().UTC().Format("2006-01-02")
		for alias, row := range curatedRates {
			r, _ := cost.LookupRate(rates, row, today)
			if r == nil {
				continue
			}
			std := tokenRates{Input: r.Input, CachedInput: r.Cached, CacheWrite: r.Creation, Output: r.Output}
			long := std
			if r.LongContext > 0 {
				long = tokenRates{Input: r.Input * r.LongInput, CachedInput: r.Cached * r.LongInput,
					CacheWrite: r.Creation * r.LongInput, Output: r.Output * r.LongOutput}
			}
			curatedPrices[alias] = aliasPrice{Standard: std, Long: &long, MarginBps: curatedMarginBps}
		}
	})
	return curatedPrices
}

// gatewayPrice returns how the gateway prices alias, or false when unknown.
func gatewayPrice(alias string) (aliasPrice, bool) {
	if isCoreAlias(alias) {
		return aliasPrice{Standard: coreDefaults}, true
	}
	p, ok := loadCuratedPrices()[alias]
	return p, ok
}

// usd prices one request the way inferenceCostNanos does. prompt_tokens
// includes cache reads and writes. Cache writes bill at their own rate only
// for curated models; core bills them as input.
func (p aliasPrice) usd(u Usage) float64 {
	prompt := max(0, u.PromptTokens)
	cached := min(max(0, u.CachedTokens), prompt)
	uncached := prompt - cached
	rates := p.Standard
	if p.Long != nil && prompt > gatewayLongContext {
		rates = *p.Long
	}
	writes := 0
	if p.Long != nil {
		writes = min(max(0, u.CacheWriteTokens), uncached)
	}
	base := float64(uncached-writes)*rates.Input + float64(writes)*rates.CacheWrite +
		float64(cached)*rates.CachedInput + float64(max(0, u.CompletionTokens))*rates.Output
	return base / 1e6 * (1 + float64(p.MarginBps)/10_000)
}
