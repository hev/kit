package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/hev/kit/internal/dispatch"
	"github.com/spf13/cobra"
)

// orchestrateLocalBusy and orchestrateLocalStop are apply --replace's view
// of a local orchestrator; tests replace them.
var orchestrateLocalBusy = dispatch.OrchestratorBusy
var orchestrateLocalStop = func(name string) error { return dispatch.OrchestratorControl(name, "stop", "") }

// replaceStopWait bounds how long apply --replace waits for a stopped
// orchestrator's supervisor to exit.
var replaceStopWait = 60 * time.Second

const replacePoll = 200 * time.Millisecond

// replaceLocalOrchestrator stops NAME on this host when its supervisor or a
// round may be running, and waits for it to exit. Under dry it only says what
// it would do.
func replaceLocalOrchestrator(cmd *cobra.Command, name, host string, dry bool) error {
	if orchestrateLocalBusy(name) == nil {
		return nil
	}
	out := cmd.OutOrStdout()
	if dry {
		fmt.Fprintf(out, "would replace running orchestrator %s on %s (stop it, then apply)\n", name, host)
		return nil
	}
	if err := orchestrateLocalStop(name); err != nil {
		return fmt.Errorf("--replace: stop orchestrator %s on %s: %w", name, host, err)
	}
	deadline := time.Now().Add(replaceStopWait)
	for orchestrateLocalBusy(name) != nil {
		if time.Now().After(deadline) {
			return fmt.Errorf("--replace: stopped orchestrator %s on %s, but it was still running after %s; apply again once hev orchestrate ls shows it stopped", name, host, replaceStopWait)
		}
		select {
		case <-cmd.Context().Done():
			return cmd.Context().Err()
		case <-time.After(replacePoll):
		}
	}
	fmt.Fprintf(out, "stopped running orchestrator %s on %s\n", name, host)
	return nil
}

// orchestratorEnded are the states with nothing left to stop.
func orchestratorEnded(state string) bool {
	switch state {
	case "stopped", "complete", "handed-off", "broken":
		return true
	}
	return false
}

// replaceRemoteOrchestrator stops NAME on a remote host when that host lists
// it open. It reports whether it stopped one.
func replaceRemoteOrchestrator(cmd *cobra.Command, call func(string, dispatch.Request) (dispatch.Response, error), name, host string, dry bool) (bool, error) {
	list, err := call(host, dispatch.Request{Action: "list"})
	if err != nil {
		return false, fmt.Errorf("--replace: list orchestrators on %s: %w", host, err)
	}
	running := false
	for _, row := range list.Rows {
		if row.Kind == "orch" && row.Name == "o-"+name && !orchestratorEnded(row.State) {
			running = true
		}
	}
	if !running {
		return false, nil
	}
	out := cmd.OutOrStdout()
	if dry {
		fmt.Fprintf(out, "would replace running orchestrator %s on %s (stop it, then apply)\n", name, host)
		return false, nil
	}
	if _, err := call(host, dispatch.Request{Action: "stop", Name: "o-" + name}); err != nil {
		return false, fmt.Errorf("--replace: stop orchestrator %s on %s: %w", name, host, err)
	}
	fmt.Fprintf(out, "stopped running orchestrator %s on %s\n", name, host)
	return true, nil
}

// applyRemoteAfterStop applies on a remote host. After a --replace stop the
// old supervisor may take a moment to exit; the host refuses an apply until
// it has, so that refusal is retried for a bounded time.
func applyRemoteAfterStop(call func(string, dispatch.Request) (dispatch.Response, error), host string, req dispatch.Request, stopped bool) error {
	deadline := time.Now().Add(replaceStopWait)
	for {
		_, err := call(host, req)
		if err == nil || !stopped || !strings.Contains(err.Error(), "stop orchestrator before applying changes") || time.Now().After(deadline) {
			return err
		}
		time.Sleep(replacePoll)
	}
}
