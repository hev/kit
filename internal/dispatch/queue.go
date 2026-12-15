package dispatch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Queue entries live beside run directories, under the same receiver root lock.
// Persist requests, never credentials or resolved launch environment values.
type queueEntry struct {
	Request  Request   `json:"request"`
	Enqueued time.Time `json:"enqueued"`
	// Waiting is why the head last stayed queued (host or class full), shown
	// in dispatch ls so a wedged FIFO is not silent.
	Waiting string `json:"waiting,omitempty"`
}

func queuePath(name string) string { return filepath.Join(Root(), ".queue", name+".json") }
func queueEntries() ([]queueEntry, error) {
	entries := []queueEntry{}
	files, err := os.ReadDir(filepath.Join(Root(), ".queue"))
	if os.IsNotExist(err) {
		return entries, nil
	}
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if filepath.Ext(f.Name()) != ".json" {
			continue
		}
		var e queueEntry
		if err := readJSON(filepath.Join(Root(), ".queue", f.Name()), &e); err != nil {
			return nil, err
		}
		entries = append(entries, e)
	}
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].Enqueued.Equal(entries[j].Enqueued) {
			return entries[i].Request.Name < entries[j].Request.Name
		}
		return entries[i].Enqueued.Before(entries[j].Enqueued)
	})
	return entries, nil
}

// enqueue is called with the root lock held. Validate before accepting custody.
func enqueue(q Request) (Response, error) {
	o, err := Parse(q.Order)
	if err != nil {
		return Response{}, err
	}
	if o.Name != q.Name || q.Meta.Name != q.Name || q.Meta.Parent != "" {
		return Response{}, fmt.Errorf("invalid queued order")
	}
	if exists(filepath.Join(Root(), q.Name)) || exists(queuePath(q.Name)) {
		return Response{}, fmt.Errorf("%w: %s", errRunExists, q.Name)
	}
	cfg, err := targetPolicy()
	if err != nil {
		return Response{}, err
	}
	workspace := cfg.Workspace
	if workspace == "" {
		workspace = q.Workspace
	}
	if err := admitRepo(cfg.Admission, resolveRepo(o.Repo, workspace), o.Repo, o.Host); err != nil {
		return Response{}, err
	}
	// The order's own skills: refuse two modes or an unknown skill now rather
	// than when a slot frees. A recipe's skills are known only at launch,
	// where the full check runs again.
	if _, err := resolveSkills(o.Skills); err != nil {
		return Response{}, err
	}
	if q.APILocalOnly && o.Host == "" {
		o.Host = q.Meta.Host
	}
	o.Tag = ResolveTag(o, q.Meta.Tag, q.Orchestrator)
	q.Meta.Order = o
	q.Meta.Swarm = swarmIdentity(q.Orchestrator)
	entries, err := queueEntries()
	if err != nil {
		return Response{}, err
	}
	q.Meta.Start = time.Now().UTC()
	// Serialize FIFO order even if the receiver wall clock moves backwards.
	if len(entries) > 0 && !q.Meta.Start.After(entries[len(entries)-1].Enqueued) {
		q.Meta.Start = entries[len(entries)-1].Enqueued.Add(time.Nanosecond)
	}
	q.Meta.LaunchEnv = nil
	q.Meta.LaunchResolved = false
	q.ReserveClass, q.ClassToken, q.MirrorSnapshot = false, "", false
	q.Meta.HarnessWrapper = nil
	if err := os.MkdirAll(filepath.Dir(queuePath(q.Name)), 0700); err != nil {
		return Response{}, err
	}
	if err := WriteJSON(queuePath(q.Name), queueEntry{Request: q, Enqueued: q.Meta.Start}); err != nil {
		return Response{}, err
	}
	return Response{Tag: o.Tag, Message: fmt.Sprintf("queued %s (position %d)", q.Name, len(entries)+1)}, nil
}
func controlQueued(q Request) (Response, bool, error) {
	unlock, err := lockRoot()
	if err != nil {
		return Response{}, false, err
	}
	defer unlock()
	entries, err := queueEntries()
	if err != nil {
		return Response{}, false, err
	}
	for i, e := range entries {
		if e.Request.Name != q.Name {
			continue
		}
		if err := checkRunWorkspace(q.WorkspaceName, e.Request.Meta); err != nil {
			return Response{}, true, err
		}
		meta, _ := json.Marshal(e.Request.Meta.Order)
		r := Response{Tag: e.Request.Meta.Tag, Message: fmt.Sprintf("queued %s (position %d): waiting for a free host slot and earlier FIFO orders", q.Name, i+1), Files: map[string]string{"order.md": e.Request.Order, "meta.json": string(meta)}}
		if q.Action == "stop" {
			if q.MirrorSnapshot {
				r.MirroredOrder = queuedMirror(e, "halted", time.Now().UTC())
			}
			if q.APILocalOnly {
				return r, true, cancelQueuedAPI(e)
			}
			err = os.Remove(queuePath(q.Name))
			if err != nil {
				r.MirroredOrder = nil
			}
			r.Message = "cancelled queued " + q.Name
		}
		return r, true, err
	}
	return Response{}, false, nil
}

// SweepQueue is safe to call concurrently from hevd, a scheduled task, and
// finishing supervisors. Handle rechecks the FIFO head and capacity under lock.
// A dead supervisor has no reservation; queued work needs no surviving parent.
func SweepQueue() error { return sweepQueue("") }

func sweepQueue(exclude string) error {
	if !exists(filepath.Join(Root(), ".queue")) {
		return nil
	}
	for {
		unlock, err := lockRoot()
		if err != nil {
			return err
		}
		// Reap harnesses whose supervisor crashed so the backstop does not
		// overlap orphaned work with the next order.
		dirs, scanErr := os.ReadDir(Root())
		if scanErr != nil {
			unlock()
			return scanErr
		}
		for _, d := range dirs {
			dir := filepath.Join(Root(), d.Name())
			if d.IsDir() && ValidName(d.Name()) && d.Name() != exclude &&
				!processRecordMayBeLive(filepath.Join(dir, "supervisor.json")) &&
				!processRecordMayBeLive(filepath.Join(dir, "admission.json")) &&
				!processRecordBlocksLaunch(filepath.Join(dir, "supervisor.json")) &&
				!processRecordBlocksLaunch(filepath.Join(dir, "admission.json")) &&
				!processRecordUnknownOrMalformed(filepath.Join(dir, "harness.json")) &&
				!recoveryRecordBlocksLaunch(dir) {
				if err := queueReapOrUnlinkHarness(dir); err != nil {
					unlock()
					return err
				}
			}
		}
		entries, err := queueEntries()
		if err == nil && len(entries) > 0 {
			// A receiver can die between creating a run and removing its queue
			// entry. Preserve that run for inspection and advance the FIFO once
			// its admission owner is gone; never launch the same name twice.
			dir := filepath.Join(Root(), entries[0].Request.Name)
			admPath := filepath.Join(dir, "admission.json")
			if exists(dir) && !processRecordMayBeLive(admPath) && !processRecordBlocksLaunch(admPath) {
				if !queueDirBlocksAdmissionOverwrite(dir) {
					var m Meta
					if readJSON(filepath.Join(dir, "meta.json"), &m) != nil {
						if err = WriteJSON(filepath.Join(dir, "meta.json"), entries[0].Request.Meta); err != nil {
							unlock()
							return err
						}
					}
					var result Result
					if readJSON(filepath.Join(dir, "result.json"), &result) != nil || result.End.IsZero() {
						result = Result{AdmissionFailed: true, ExitCode: 1, Start: entries[0].Enqueued, End: time.Now().UTC(), Error: "receiver interrupted during queue admission; inspect before rework"}
						if err = WriteJSON(filepath.Join(dir, "result.json"), result); err != nil {
							unlock()
							return err
						}
					}
				}
				err = os.Remove(queuePath(entries[0].Request.Name))
				unlock()
				if err != nil {
					return err
				}
				continue
			}
		}
		unlock()
		if err != nil || len(entries) == 0 {
			return err
		}
		q := entries[0].Request
		q.Dequeue = true
		q.excludeFinished = exclude
		_, err = Handle(q)
		if err != nil {
			// Capacity races, a full class and another sweeper claiming the
			// head are normal: the head waits for its slot.
			if strings.Contains(err.Error(), "host full") || errors.Is(err, errClassFull) {
				return noteQueueWait(q.Name, "waiting: "+err.Error())
			}
			if strings.Contains(err.Error(), "queue head changed") {
				return nil
			}
			// Admission can fail before a directory exists (changed policy,
			// paused orchestrator, exhausted budget). Retain a visible failure
			// and advance rather than permanently wedging the FIFO.
			unlock, lockErr := lockRoot()
			if lockErr != nil {
				return lockErr
			}
			if exists(queuePath(q.Name)) {
				dir := filepath.Join(Root(), q.Name)
				admPath := filepath.Join(dir, "admission.json")
				supPath := filepath.Join(dir, "supervisor.json")
				if processRecordMayBeLive(admPath) || processRecordBlocksLaunch(admPath) || supervisorLive(dir) || processRecordMayBeLive(supPath) || processRecordBlocksLaunch(supPath) {
					unlock()
					return nil
				}
				if exists(dir) && queueDirBlocksAdmissionOverwrite(dir) {
					if e := os.Remove(queuePath(q.Name)); e != nil {
						unlock()
						return e
					}
					unlock()
					continue
				}
				if e := os.MkdirAll(dir, 0700); e != nil {
					unlock()
					return e
				}
				if e := os.WriteFile(filepath.Join(dir, "order.md"), []byte(q.Order), 0600); e != nil {
					unlock()
					return e
				}
				if e := WriteJSON(filepath.Join(dir, "meta.json"), q.Meta); e != nil {
					unlock()
					return e
				}
				if e := WriteJSON(filepath.Join(dir, "result.json"), Result{AdmissionFailed: true, ExitCode: 1, Start: q.Meta.Start, End: time.Now().UTC(), Error: err.Error()}); e != nil {
					unlock()
					return e
				}
				if e := os.Remove(queuePath(q.Name)); e != nil {
					unlock()
					return e
				}
			}
			unlock()
			// Nobody is waiting on a queued admission: say it failed.
			noticeAdmissionFailure(filepath.Join(Root(), q.Name))
		}
	}
}

// SelectQueueHost always searches free hosts first, then a reachable queue.
func SelectQueueHost(c Config, inv map[string]Response) (string, error) {
	if n, err := SelectHost(c, inv); err == nil {
		return n, nil
	}
	if r, ok := inv[c.DefaultHost]; ok && r.Error == "" {
		return c.DefaultHost, nil
	}
	for _, n := range SortedHosts(inv) {
		if inv[n].Error == "" {
			return n, nil
		}
	}
	return "", fmt.Errorf("no reachable hosts")
}

// SweepQueueBackstop hands recovery to the installed receiver entry point,
// rather than supervising work with the daemon's potentially older binary.
// Owners can select an environment-loading receiver wrapper explicitly.
func SweepQueueBackstop() error {
	if !exists(filepath.Join(Root(), ".queue")) {
		return nil
	}
	receiver := os.Getenv("HEV_DISPATCH_RECEIVER")
	if receiver == "" {
		receiver = "hev"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := helperCommand(ctx, receiver, "dispatch", "sweep")
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("receiver queue sweep: %w: %s", err, out)
	}
	return nil
}

// noteQueueWait records why a queued order is still waiting. It rewrites the
// entry only when the reason changes, under the root lock, and leaves an
// entry another sweeper has already admitted alone.
func noteQueueWait(name, reason string) error {
	unlock, err := lockRoot()
	if err != nil {
		return err
	}
	defer unlock()
	var e queueEntry
	if readJSON(queuePath(name), &e) != nil || e.Waiting == reason {
		return nil
	}
	e.Waiting = reason
	return WriteJSON(queuePath(name), e)
}
