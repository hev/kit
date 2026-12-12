//go:build !linux

package sandbox

import (
	"context"
)

type vmRunner struct{ scratch string }

func (*vmRunner) Init(context.Context) error                     { return unsupported }
func (*vmRunner) Run(context.Context, string, RunnerOrder) error { return unsupported }
