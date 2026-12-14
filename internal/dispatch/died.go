package dispatch

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/hev/kit/internal/platformops"
)

const diedLaunchGrace = 5 * time.Second

// SweepDiedRuns delivers at most one automatic notice per attempt. Its first
// sweep persists a cutoff: only attempts started after that cutoff qualify,
// even if an older attempt was still running at installation. Restarts keep
// the cutoff, so a supervisor lost during a reboot can still be reported.
func SweepDiedRuns(ctx context.Context) error {
	return sweepDiedRuns(ctx, time.Now().UTC(), notifyDetachedResult)
}

func sweepDiedRuns(ctx context.Context, now time.Time, send func(context.Context, []string, Meta, Result) error) error {
	if err := os.MkdirAll(Root(), 0700); err != nil {
		return err
	}
	unlock, err := lockDiedSweep(ctx)
	if err != nil {
		return err
	}
	path := filepath.Join(Root(), ".died-sweep.json")
	var cutoff time.Time
	err = readJSON(path, &cutoff)
	if os.IsNotExist(err) {
		err = WriteJSON(path, now)
		unlock()
		return err
	}
	unlock()
	if err != nil {
		return err
	}
	dirs, err := os.ReadDir(Root())
	if err != nil {
		return err
	}
	var sweepErr error
	for _, entry := range dirs {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !entry.IsDir() || !ValidName(entry.Name()) {
			continue
		}
		if err := sweepDiedRun(ctx, filepath.Join(Root(), entry.Name()), cutoff, now, send); err != nil && sweepErr == nil {
			sweepErr = err
		}
	}
	return errors.Join(sweepErr, ctx.Err())
}

func sweepDiedRun(ctx context.Context, dir string, cutoff, now time.Time, send func(context.Context, []string, Meta, Result) error) error {
	path := filepath.Join(dir, "result.json")
	var r Result
	if readJSON(path, &r) != nil || !diedNoticeEligible(r, cutoff, now) {
		return nil
	}
	unlock, err := lockDiedSweep(ctx)
	if err != nil {
		return err
	}
	var m Meta
	r = Result{}
	if readJSON(path, &r) != nil || !diedNoticeEligible(r, cutoff, now) ||
		readJSON(filepath.Join(dir, "meta.json"), &m) != nil || m.Imported || m.Forward != nil ||
		exists(filepath.Join(dir, "stop")) ||
		exists(queuePath(filepath.Base(dir))) ||
		processRecordLiveContext(ctx, filepath.Join(dir, "admission.json")) ||
		processRecordLiveContext(ctx, filepath.Join(dir, "supervisor.json")) ||
		processRecordLiveContext(ctx, filepath.Join(dir, "harness.json")) ||
		processRecordMayBeLive(filepath.Join(dir, "admission.json")) ||
		processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) ||
		processRecordMayBeLive(filepath.Join(dir, "harness.json")) ||
		processRecordBlocksLaunch(filepath.Join(dir, "admission.json")) ||
		processRecordBlocksLaunch(filepath.Join(dir, "supervisor.json")) ||
		processRecordBlocksLaunch(filepath.Join(dir, "harness.json")) ||
		processRecordUnknownOrMalformed(filepath.Join(dir, "harness.json")) ||
		recoveryRecordBlocksLaunch(dir) ||
		recoveryPending(dir, r) {
		unlock()
		return nil
	}
	cfg, configErr := Load(m.ConfigPath)
	if m.Reply == "" && len(cfg.Notify) == 0 {
		unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		unlock()
		return err
	}

	// Claim before sending. An interrupted send has an unknown outcome, so
	// only explicit recovery (adopt) may retry it. Keep the claim on the
	// result so rework archives it with the attempt it belongs to.
	r.DiedNoticeStart = r.Start
	r.NotifyError = "died notification delivery unconfirmed"
	err = WriteJSON(path, r)
	unlock()
	if err != nil {
		return err
	}

	notifyError := ""
	switch {
	case configErr != nil:
		notifyError = "died notification config could not be loaded"
	default:
		if err := send(ctx, cfg.Notify, m, r); err != nil {
			// Child output and config errors can contain secrets and paths.
			notifyError = "died notification delivery failed"
			if ctx.Err() != nil {
				notifyError = "died notification delivery interrupted: " + ctx.Err().Error()
			}
		}
	}

	// Give the result update a short independent budget after send times out.
	// The persisted claim already leaves an adoptable error if the lock is busy.
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 250*time.Millisecond)
	defer cancel()
	unlock, err = lockDiedSweep(recordCtx)
	if err != nil {
		return err
	}
	defer unlock()
	var latest Result
	if readJSON(path, &latest) != nil || !latest.Start.Equal(r.Start) || latest.NotifyError != r.NotifyError ||
		processRecordBlocksLaunch(filepath.Join(dir, "admission.json")) ||
		processRecordBlocksLaunch(filepath.Join(dir, "supervisor.json")) ||
		processRecordBlocksLaunch(filepath.Join(dir, "harness.json")) ||
		recoveryRecordBlocksLaunch(dir) ||
		recoveryPending(dir, latest) {
		return nil
	}
	var owner Meta
	if readJSON(filepath.Join(dir, "meta.json"), &owner) != nil || owner.Reply != m.Reply {
		return nil
	}
	latest.NotifyError = notifyError
	return WriteJSON(path, latest)
}

func diedNoticeEligible(r Result, cutoff, now time.Time) bool {
	return State(&r, false) == "died" && !r.Halted && !r.Stopped &&
		r.Start.After(cutoff) && now.Sub(r.Start) >= diedLaunchGrace &&
		!r.DiedNoticeStart.Equal(r.Start)
}

func lockDiedSweep(ctx context.Context) (func(), error) {
	for ctx.Err() == nil {
		unlock, err := tryWorkspaceDispatchLock()
		if err == nil {
			return unlock, nil
		}
		if !platformops.IsLockBusy(err) && !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("lock dispatch for died sweep: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(25 * time.Millisecond):
		}
	}
	return nil, ctx.Err()
}
