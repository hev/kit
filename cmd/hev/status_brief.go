package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/hev/kit/internal/daemon"
	"github.com/hev/kit/internal/evidence"
	"github.com/hev/kit/internal/reviews"
	"github.com/spf13/cobra"
)

// statusBrief is what hev s --brief prints, gathered once so it can be
// written (and tested) without a live daemon.
type statusBrief struct {
	running       bool
	status        daemon.Status
	statusErr     error
	storage       string // writeStorage's lines
	disk          diskUsage
	usageWarnings []string
	skills        []skillState
}

// skillsSummary is the one skills line: how many bundled skills are current
// and how many have drifted (missing or stale, which hev skills sync repairs)
// or were edited here. Skills this machine does not target are not counted.
func skillsSummary(states []skillState) string {
	var current, drifted, edited int
	for _, s := range states {
		switch {
		case s.State == "current":
			current++
		case s.State == "missing" || s.State == "stale":
			drifted++
		case s.State == "locally edited" || s.State == notHevs:
			edited++
		}
	}
	line := fmt.Sprintf("skills: %d current", current)
	if drifted > 0 {
		line += fmt.Sprintf(", %d drifted", drifted)
	}
	if edited > 0 {
		line += fmt.Sprintf(", %d locally edited", edited)
	}
	if drifted > 0 {
		line += " (hev skills sync)"
	}
	return line
}

// writeStatusBrief is hev s --brief: daemon state, last run, units indexed,
// last error, storage, a disk usage total and one skills line. It leaves out
// the per-skill table and the raw launchctl or systemd dump.
func writeStatusBrief(w io.Writer, b statusBrief) {
	var o strings.Builder
	if b.running {
		o.WriteString("Daemon: running\n")
	} else {
		o.WriteString("Daemon: stopped\n")
	}
	if b.statusErr == nil {
		fmt.Fprintf(&o, "Last run: %s\n", b.status.LastRun.Format(time.RFC3339))
		fmt.Fprintf(&o, "Units indexed: %d\n", b.status.UnitsIndexed)
		lastError := b.status.LastError
		if lastError == "" {
			lastError = "none"
		}
		fmt.Fprintf(&o, "Last error: %s\n", strings.SplitN(lastError, "\n", 2)[0])
	} else {
		o.WriteString("Last run: never (no daemon status yet)\n")
	}
	if len(b.usageWarnings) > 0 {
		fmt.Fprintf(&o, "LowQuota: %s\n", strings.Join(b.usageWarnings, ", "))
	}
	o.WriteString(b.storage)
	bound := ""
	if b.disk.Partial {
		bound = "≥"
	}
	fmt.Fprintf(&o, "Disk usage (%s): %s%s\n", tildePath(b.disk.Root), bound, evidenceBytes(b.disk.Total))
	o.WriteString(skillsSummary(b.skills) + "\n")
	fmt.Fprint(w, scrubShown(o.String()))
}

// runStatusBrief gathers and prints hev s --brief.
func runStatusBrief(cmd *cobra.Command) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	states, err := syncSkills(home, machineSkillAudience(home, io.Discard), false, false, nil)
	if err != nil {
		return err
	}
	b := statusBrief{running: len(findDaemonPIDs()) > 0, skills: states, usageWarnings: cachedUsageWarnings()}
	b.status, b.statusErr = daemon.ReadStatus()
	if cfg, err := daemon.LoadConfig(); err == nil {
		st, stErr := daemon.RunningStorage()
		var storage bytes.Buffer
		writeStorage(&storage, cfg, st, stErr)
		b.storage = storage.String()
	}
	b.disk = measureDiskUsage(home, evidence.Root(), reviews.Root())
	writeStatusBrief(cmd.OutOrStdout(), b)
	return nil
}
