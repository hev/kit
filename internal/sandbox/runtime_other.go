//go:build !linux

package sandbox

import (
	"context"
	"errors"
	"time"
)

var unsupported = errors.New("sandbox: local build/warm/restore requires Linux x86_64 with /dev/kvm; use a configured sandbox host")

type VM struct{ ID string }
type RunRequest struct {
	OnFiles func(map[string]string) `json:"-"`
	Argv    []string                `json:"argv"`
	Env     map[string]string       `json:"env"`
	Input   string                  `json:"input"`
	Timeout int                     `json:"timeout"`
}
type RunResult struct {
	Code   int               `json:"code"`
	Files  map[string]string `json:"files"`
	Bundle string            `json:"bundle"`
}

func (s Store) Build(context.Context, string) error                        { return unsupported }
func (s Store) Warm(context.Context, string, string, string, string) error { return unsupported }
func (s Store) Restore(context.Context, string, string, string, Recipe) (*VM, time.Duration, error) {
	return nil, 0, unsupported
}
func Bundle(context.Context, string, string) (string, error) { return "", unsupported }
func (v *VM) Run(context.Context, RunRequest, func([]byte)) (RunResult, error) {
	return RunResult{}, unsupported
}
func (v *VM) Checkout(context.Context, string, string) error { return unsupported }
func (v *VM) Close() error                                   { return nil }
func activeList(Store) []Active                              { return []Active{} }
func (s Store) Remove(string) error                          { return unsupported }
func leased(string) bool                                     { return true }

func (s Store) lock(context.Context, string) (func(), error) { return func() {}, nil }
func (s Store) cleanStale()                                  {}
