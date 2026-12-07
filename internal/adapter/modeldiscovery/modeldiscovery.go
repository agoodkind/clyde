// Package modeldiscovery defines the provider-neutral contract for listing the
// models an upstream account offers.
package modeldiscovery

import "context"

// Model is one upstream model and the capabilities its provider reports.
type Model struct {
	ID               string
	DisplayName      string
	Line             string
	MaxInputTokens   int
	MaxOutputTokens  int
	Efforts          []string
	SupportsVision   bool
	AdaptiveThinking bool
}

// Lister returns the models that one upstream account offers.
type Lister interface {
	ListModels(ctx context.Context) ([]Model, error)
}
