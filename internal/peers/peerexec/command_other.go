//go:build !unix

package peerexec

import "os/exec"

func configure(_ *exec.Cmd, _ bool) {}

func killGroup(cmd *exec.Cmd) error { return cmd.Process.Kill() }
