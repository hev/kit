package foh

import "context"

// Provider streams a chat request through a hosted or local inference server.
type Provider interface {
	ID() string
	Stream(context.Context, ChatRequest, func(Delta)) (ChatResult, error)
}

// ProviderSecrets returns the active gateway credentials for redaction.
func ProviderSecrets(p Provider) []string {
	if holder, ok := p.(interface{ Secrets() []string }); ok {
		return holder.Secrets()
	}
	return nil
}
