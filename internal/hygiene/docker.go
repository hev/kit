package hygiene

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	// DefaultDockerTimeout bounds each read-only Docker query other than system df.
	DefaultDockerTimeout = 30 * time.Second
	// DefaultDockerDFTimeout allows extra time for Docker to scan filesystem usage.
	DefaultDockerDFTimeout = 2 * time.Minute
	// DefaultDockerPruneTimeout bounds each Docker cleanup step.
	DefaultDockerPruneTimeout = 10 * time.Minute
	// DefaultDockerRoot is where the Docker daemon keeps its data by default.
	DefaultDockerRoot = "/var/lib/docker"
	// PersistentVolumeLabel marks a named volume that no prune may remove.
	PersistentVolumeLabel = "hev.persistent=true"
	// maxSystemOutput caps the stdout read from docker or the system helper.
	maxSystemOutput = 4 << 20
	// maxDockerUsageRows caps the rows parsed from docker system df.
	maxDockerUsageRows = 16
	// minAnonymousVolumePruneAPI is the first Docker API whose `volume prune`
	// spares named volumes unless -a is given. Older daemons prune every
	// unused volume, so the system pass skips volume pruning there.
	minAnonymousVolumePruneAPI = "1.42"
)

// persistentVolumeFilter is the filter every all-volumes prune must carry.
var persistentVolumeFilter = "label!=" + PersistentVolumeLabel

// DockerUsage is one row of `docker system df`.
type DockerUsage struct {
	Type             string `json:"type"`
	TotalCount       int    `json:"total_count"`
	Active           int    `json:"active"`
	Size             string `json:"size"`
	SizeBytes        uint64 `json:"size_bytes"`
	Reclaimable      string `json:"reclaimable"`
	ReclaimableBytes uint64 `json:"reclaimable_bytes"`
}

// DockerAction is one planned or executed Docker cleanup command.
type DockerAction struct {
	Command        string   `json:"command"`
	Action         string   `json:"action"` // "ran", "planned", "skipped", "refused", "failed"
	ReclaimedBytes uint64   `json:"reclaimed_bytes,omitempty"`
	Reason         string   `json:"reason,omitempty"`
	VolumeCount    int      `json:"volume_count,omitempty"`
	ContainerNames []string `json:"container_names,omitempty"`
}

// DockerReport describes Docker disk usage and the system pass's prune actions.
type DockerReport struct {
	// Delegated is true when the report came from the root system helper.
	Delegated     bool                `json:"delegated,omitempty"`
	APIVersion    string              `json:"api_version,omitempty"`
	Usage         []DockerUsage       `json:"usage,omitempty"`
	TopVolumes    []DockerVolumeUsage `json:"top_volumes,omitempty"`
	Actions       []DockerAction      `json:"actions,omitempty"`
	BytesFreed    int64               `json:"bytes_freed"`
	SkippedReason string              `json:"skipped_reason,omitempty"`
	Error         string              `json:"error,omitempty"`
}

// TotalReclaimableBytes sums the reclaimable bytes across all usage rows.
func (d *DockerReport) TotalReclaimableBytes() uint64 {
	if d == nil {
		return 0
	}
	var total uint64
	for _, u := range d.Usage {
		total += u.ReclaimableBytes
	}
	return total
}

// defaultSystemExec runs name with argv (never through a shell), discards
// stdin, caps stdout and returns stdout only.
func defaultSystemExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdin = nil
	cmd.WaitDelay = 5 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &limitedWriter{w: &out, n: maxSystemOutput}
	cmd.Stderr = io.Discard
	err := cmd.Run()
	return out.Bytes(), err
}

type limitedWriter struct {
	w io.Writer
	n int64
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	full := len(p)
	if l.n <= 0 {
		return full, nil
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.w.Write(p)
	l.n -= int64(n)
	if err != nil {
		return n, err
	}
	return full, nil
}

func (r Runner) systemExec(ctx context.Context, name string, args ...string) ([]byte, error) {
	if r.SystemExec != nil {
		return r.SystemExec(ctx, name, args...)
	}
	return defaultSystemExec(ctx, name, args...)
}

func (r Runner) dockerTimeout() time.Duration {
	if r.DockerTimeout > 0 {
		return r.DockerTimeout
	}
	return DefaultDockerTimeout
}

func (r Runner) dockerPruneTimeout() time.Duration {
	if r.DockerPruneTimeout > 0 {
		return r.DockerPruneTimeout
	}
	return DefaultDockerPruneTimeout
}

// DockerPrunePlan returns the prune argv lists (without the leading "docker")
// the system pass runs for cfg, in order. Volume pruning never passes -a unless
// cfg opts in, and then always with the hev.persistent label filter.
func DockerPrunePlan(cfg Config) [][]string {
	until := "until=" + cfg.PruneDockerAfter
	if cfg.PruneDockerAfter == "" {
		until = "until=" + DefaultPruneDockerAfter.String()
	}
	plan := [][]string{
		{"container", "prune", "-f", "--filter", until},
		{"network", "prune", "-f"},
		{"volume", "prune", "-f", "--filter", persistentVolumeFilter},
	}
	if cfg.PruneUnlabeledNamedVolumes {
		plan = append(plan, []string{"volume", "prune", "-af", "--filter", persistentVolumeFilter})
	}
	plan = append(plan,
		[]string{"builder", "prune", "-af", "--filter", until},
		[]string{"image", "prune", "-af", "--filter", until},
	)
	return plan
}

// CheckDockerPrune allows only the prune subcommands the system pass uses
// and requires the persistent-label exclusion on every volume prune.
func CheckDockerPrune(args []string) error {
	if len(args) < 2 || args[1] != "prune" {
		return errors.New("not a docker prune command")
	}
	switch args[0] {
	case "container", "network", "volume", "builder", "image":
	default:
		return errors.New("docker prune subcommand is not allowed")
	}
	if args[0] != "volume" {
		return nil
	}
	for i := 2; i < len(args); i++ {
		if args[i] == "--filter="+persistentVolumeFilter ||
			(args[i] == "--filter" && i+1 < len(args) && args[i+1] == persistentVolumeFilter) {
			return nil
		}
	}
	return errors.New("refusing docker volume prune without --filter " + persistentVolumeFilter)
}

// dockerAvailable returns the daemon API version, or a skip reason when docker
// is missing or its daemon is unreachable.
func (r Runner) dockerAvailable(ctx context.Context) (string, string) {
	tctx, cancel := context.WithTimeout(ctx, r.dockerTimeout())
	defer cancel()
	out, err := r.systemExec(tctx, "docker", "version", "--format", "{{.Server.APIVersion}}")
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return "", "docker is not installed"
	case errors.Is(tctx.Err(), context.DeadlineExceeded):
		return "", "docker daemon did not answer in time"
	case err != nil:
		return "", "docker daemon is unreachable"
	}
	v := strings.TrimSpace(string(out))
	if !apiVersionPattern(v) {
		return "", "docker daemon reported no API version"
	}
	return v, ""
}

func apiVersionPattern(v string) bool {
	major, minor, ok := strings.Cut(v, ".")
	if !ok || major == "" || minor == "" || len(v) > 16 {
		return false
	}
	_, err1 := strconv.Atoi(major)
	_, err2 := strconv.Atoi(minor)
	return err1 == nil && err2 == nil
}

// apiAtLeast compares dotted Docker API versions numerically.
func apiAtLeast(v, min string) bool {
	vMaj, vMin, _ := strings.Cut(v, ".")
	mMaj, mMin, _ := strings.Cut(min, ".")
	a, _ := strconv.Atoi(vMaj)
	b, _ := strconv.Atoi(vMin)
	c, _ := strconv.Atoi(mMaj)
	d, _ := strconv.Atoi(mMin)
	return a > c || (a == c && b >= d)
}

// dockerDiskUsage runs the read-only `docker system df` query.
func (r Runner) dockerDiskUsage(ctx context.Context) ([]DockerUsage, error) {
	out, err := r.systemExec(ctx, "docker", "system", "df", "--format", "{{json .}}")
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
			return nil, errDockerDFTimeout
		}
		return nil, errors.New("docker system df failed")
	}
	if len(out) >= maxSystemOutput {
		return nil, errors.New("docker system df output exceeded the size limit")
	}
	usage, err := ParseDockerSystemDF(out)
	if err != nil {
		return nil, err
	}
	return usage, nil
}

// ParseDockerSystemDF parses `docker system df --format '{{json .}}'` output.
func ParseDockerSystemDF(out []byte) ([]DockerUsage, error) {
	var rows []DockerUsage
	sc := bufio.NewScanner(bytes.NewReader(out))
	sc.Buffer(make([]byte, 0, 4096), 64<<10)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var raw struct {
			Type        string `json:"Type"`
			TotalCount  any    `json:"TotalCount"`
			Active      any    `json:"Active"`
			Size        string `json:"Size"`
			Reclaimable string `json:"Reclaimable"`
		}
		if err := json.Unmarshal(line, &raw); err != nil {
			return nil, errors.New("docker system df returned unreadable output")
		}
		if len(rows) >= maxDockerUsageRows {
			break
		}
		rows = append(rows, DockerUsage{
			Type:             safeDockerUsageType(raw.Type),
			TotalCount:       anyInt(raw.TotalCount),
			Active:           anyInt(raw.Active),
			Size:             safeDockerSize(raw.Size),
			SizeBytes:        parseDockerSize(raw.Size),
			Reclaimable:      safeDockerSize(raw.Reclaimable),
			ReclaimableBytes: parseDockerSize(raw.Reclaimable),
		})
	}
	if err := sc.Err(); err != nil {
		return nil, errors.New("docker system df returned unreadable output")
	}
	if len(rows) == 0 {
		return nil, errors.New("docker system df returned no rows")
	}
	return rows, nil
}

func anyInt(v any) int {
	switch x := v.(type) {
	case float64:
		if x < 0 || x > math.MaxInt32 {
			return 0
		}
		return int(x)
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil || n < 0 {
			return 0
		}
		return n
	}
	return 0
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

var dockerSizeUnits = map[string]float64{
	"b": 1, "": 1,
	"kb": 1e3, "mb": 1e6, "gb": 1e9, "tb": 1e12, "pb": 1e15,
	"kib": 1 << 10, "mib": 1 << 20, "gib": 1 << 30, "tib": 1 << 40, "pib": 1 << 50,
}

// parseDockerSize parses docker's human sizes such as "1.54TB", "512kB" or
// "1.2GB (20%)". Unparseable values return 0.
func parseDockerSize(s string) uint64 {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '('); i >= 0 {
		s = strings.TrimSpace(s[:i])
	}
	if s == "" {
		return 0
	}
	i := 0
	for i < len(s) && (s[i] == '.' || (s[i] >= '0' && s[i] <= '9')) {
		i++
	}
	num, err := strconv.ParseFloat(s[:i], 64)
	if err != nil || num < 0 {
		return 0
	}
	mult, ok := dockerSizeUnits[strings.ToLower(strings.TrimSpace(s[i:]))]
	if !ok {
		return 0
	}
	v := num * mult
	if v >= math.MaxUint64 {
		return math.MaxUint64
	}
	return uint64(v)
}

// parseReclaimed reads "Total reclaimed space: 1.2GB" from prune output.
func parseReclaimed(out []byte) uint64 {
	for _, line := range strings.Split(string(out), "\n") {
		if _, after, ok := strings.Cut(line, "reclaimed space:"); ok {
			return parseDockerSize(after)
		}
	}
	return 0
}

const dockerRunningFormat = "{{.ID}}\t{{.Names}}\t{{.CreatedAt}}"

var (
	dockerFullID = regexp.MustCompile(`^[0-9a-f]{64}$`)
	dockerName   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]*$`)
)

func (r Runner) staleRunningContainers(ctx context.Context, cfg Config) (ids, names []string, err error) {
	query, cancel := context.WithTimeout(ctx, r.dockerTimeout())
	defer cancel()
	out, err := r.systemExec(query, "docker", "ps", "--filter", "status=running", "--no-trunc", "--format", dockerRunningFormat)
	if errors.Is(query.Err(), context.DeadlineExceeded) {
		return nil, nil, errors.New("docker ps timed out")
	}
	if err != nil {
		return nil, nil, errors.New("docker ps failed")
	}
	if len(out) >= maxSystemOutput {
		return nil, nil, errors.New("docker ps output exceeded the size limit")
	}

	age, _ := time.ParseDuration(cfg.PruneRunningAfter) // validated by RunSystem
	cutoff := r.now().Add(-age)
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			continue
		}
		fields := strings.SplitN(strings.TrimSuffix(line, "\r"), "\t", 3)
		if len(fields) != 3 || !dockerFullID.MatchString(fields[0]) {
			return nil, nil, errors.New("docker ps returned unreadable container data")
		}
		// Full output also includes legacy link names, which contain a slash.
		// Match the primary name as Docker does in its truncated output.
		var name string
		for candidate := range strings.SplitSeq(fields[1], ",") {
			if validDockerName(candidate) {
				name = candidate
				break
			}
		}
		// Use the numeric UTC offset and discard the display timezone name.
		offsetEnd := strings.LastIndexByte(fields[2], ' ')
		if offsetEnd < 0 {
			return nil, nil, errors.New("docker ps returned an unreadable creation timestamp")
		}
		created, err := time.Parse("2006-01-02 15:04:05 -0700", fields[2][:offsetEnd])
		if err != nil {
			return nil, nil, errors.New("docker ps returned an unreadable creation timestamp")
		}
		if len(ids) < maxDockerRemovalCandidates && created.Before(cutoff) && hasDockerPrefix(name, cfg.PruneRunningPrefixes) {
			ids = append(ids, fields[0])
			names = append(names, name)
		}
	}
	return ids, names, nil
}

func (r Runner) runDockerAction(ctx context.Context, args []string, dryRun bool, act DockerAction) DockerAction {
	if dryRun {
		act.Action = "planned"
		return act
	}
	tctx, cancel := context.WithTimeout(ctx, r.dockerPruneTimeout())
	defer cancel()
	out, err := r.systemExec(tctx, "docker", args...)
	if err != nil {
		act.Action, act.Reason = "failed", "command failed"
		if errors.Is(tctx.Err(), context.DeadlineExceeded) {
			act.Reason = "timed out"
		}
		return act
	}
	act.Action = "ran"
	if len(args) > 1 && args[1] == "prune" {
		act.ReclaimedBytes = parseReclaimed(out)
	}
	return act
}

// dockerPass reports Docker disk usage and, unless dryRun, runs the bounded
// prune plan. It never returns an error: problems land in the report.
func (r Runner) dockerPass(ctx context.Context, cfg Config, dryRun, prune bool) *DockerReport {
	rep := &DockerReport{}
	api, skip := r.dockerAvailable(ctx)
	if skip != "" {
		rep.SkippedReason = skip
		return rep
	}
	rep.APIVersion = api
	dfTimeout := r.dockerDFTimeout(cfg)
	dfCtx, cancel := context.WithTimeout(ctx, dfTimeout)
	usage, err := r.dockerDiskUsage(dfCtx)
	cancel()
	if err != nil {
		rep.Error = err.Error()
	} else {
		rep.Usage = usage
		rep.TopVolumes, err = r.topDockerVolumes(ctx, dfTimeout)
		if err != nil {
			rep.Error = err.Error()
		}
	}
	if !prune {
		return rep
	}
	volumesSafe := apiAtLeast(api, minAnonymousVolumePruneAPI)
	var failures []string
	record := func(act DockerAction) {
		rep.Actions = append(rep.Actions, act)
		if act.Action == "failed" {
			failures = append(failures, act.Command+" "+act.Reason)
		}
		if act.ReclaimedBytes > math.MaxInt64-uint64(rep.BytesFreed) {
			rep.BytesFreed = math.MaxInt64
		} else {
			rep.BytesFreed += int64(act.ReclaimedBytes)
		}
	}

	r.prunePrefixedVolumes(ctx, cfg, dryRun, record)
	r.collectRegistries(ctx, cfg, dryRun, record)
	for _, args := range DockerPrunePlan(cfg) {
		if args[0] == "network" && len(cfg.PruneRunningPrefixes) > 0 {
			ids, names, err := r.staleRunningContainers(ctx, cfg)
			if err != nil {
				failures = append(failures, err.Error())
			}
			// Bound the argument list and the time spent across all removals.
			reapCtx, cancel := context.WithTimeout(ctx, r.dockerPruneTimeout())
			for batch := range slices.Chunk(ids, 128) {
				// Leave anonymous volumes to the label-filtered volume prune.
				rm := append([]string{"rm", "-f"}, batch...)
				act := DockerAction{Command: "docker rm -f", ContainerNames: names[:len(batch)]}
				record(r.runDockerAction(reapCtx, rm, dryRun, act))
				names = names[len(batch):]
				if reapCtx.Err() != nil {
					break
				}
			}
			cancel()
		}

		act := DockerAction{Command: "docker " + strings.Join(args, " ")}
		if err := CheckDockerPrune(args); err != nil {
			act.Action, act.Reason = "refused", err.Error()
			rep.Actions = append(rep.Actions, act)
			continue
		}
		if args[0] == "volume" && !volumesSafe {
			act.Action = "skipped"
			act.Reason = "docker API " + api + " is older than " + minAnonymousVolumePruneAPI + " and would prune named volumes"
			rep.Actions = append(rep.Actions, act)
			continue
		}
		record(r.runDockerAction(ctx, args, dryRun, act))
	}
	if len(failures) > 0 {
		msg := strings.Join(failures, "; ")
		if rep.Error != "" {
			msg = rep.Error + "; " + msg
		}
		rep.Error = msg
	}
	return rep
}

// RunSystem executes the root system/Docker pass: it reports `docker system df`
// and, unless dryRun, runs the bounded prune plan from DockerPrunePlan. It does
// not touch the per-user dispatch, tmp or workspace-slot hygiene.
func (r Runner) RunSystem(ctx context.Context, cfg Config, dryRun bool) (Report, error) {
	if err := cfg.Validate(); err != nil {
		return Report{}, err
	}
	if !dryRun {
		home, err := r.resolvedHome()
		if err != nil {
			return Report{}, err
		}
		// A full disk may prevent creating the lock file; pruning is exactly
		// what frees it, so only a held lock stops the pass.
		release, lockErr := r.acquireLock(home, "system.lock")
		if isLockBusy(lockErr) {
			return Report{}, errors.New("another system hygiene pass is already running")
		}
		if release != nil {
			defer release()
		}
	}
	start := r.now()
	rep := Report{
		DryRun:        dryRun,
		System:        true,
		Timestamp:     start,
		CompactedRuns: []string{},
		PrunedTmpDirs: []string{},
		APFS:          APFSResult{Action: "skipped", Reason: "system pass"},
	}
	root := r.dockerRoot()
	free, diskErr := r.diskFree(root)
	if diskErr != nil {
		root = "/"
		free, diskErr = r.diskFree(root)
	}
	if diskErr == nil {
		rep.FreeBytesBefore = free
	}
	minBytes := cfg.MinFreeBytes()
	rep.UnderPressure = diskErr == nil && minBytes > 0 && free < minBytes

	rep.Docker = r.dockerPass(ctx, cfg, dryRun, true)
	if rep.Docker.Error != "" {
		rep.Errors = append(rep.Errors, "docker: "+rep.Docker.Error)
	}

	rep.FreeBytesAfter = rep.FreeBytesBefore
	if !dryRun && diskErr == nil {
		if after, err := r.diskFree(root); err == nil {
			rep.FreeBytesAfter = after
			// Docker volume removal and registry GC do not report reclaimed
			// bytes. Use positive net reclamation without double counting
			// prune totals or subtracting unsigned values when writes win.
			if after > free && slices.ContainsFunc(rep.Docker.Actions, func(action DockerAction) bool {
				return action.Action == "ran" || action.Action == "failed"
			}) {
				net := int64(min(after-free, math.MaxInt64))
				rep.Docker.BytesFreed = max(rep.Docker.BytesFreed, net)
			}
		}
	}
	rep.BytesFreed = rep.Docker.BytesFreed
	end := r.now()
	if end.After(start) {
		rep.DurationMS = end.Sub(start).Milliseconds()
	}
	if !dryRun {
		snapshot := systemSnapshot{
			Timestamp:     end,
			FreeBytes:     rep.FreeBytesAfter,
			UnderPressure: diskErr == nil && minBytes > 0 && rep.FreeBytesAfter < minBytes,
			Docker:        rep.Docker,
		}
		if !r.writeSystemSnapshot(snapshot) {
			rep.Errors = append(rep.Errors, "could not write system hygiene status snapshot")
		}
	}
	return rep, nil
}

// SystemStatus reports current Docker disk usage without mutating anything.
func (r Runner) SystemStatus(ctx context.Context, cfg Config) (StatusReport, error) {
	if err := cfg.Validate(); err != nil {
		return StatusReport{}, err
	}
	out := StatusReport{Config: cfg, System: true}
	snapshot := r.readSystemSnapshot()
	if snapshot.fresh(r.now(), cfg) {
		snapshot.apply(&out, false)
		return out, nil
	}
	free, err := r.diskFree(r.dockerRoot())
	if err != nil {
		free, err = r.diskFree("/")
	}
	if err == nil {
		out.CurrentFreeBytes = free
		minBytes := cfg.MinFreeBytes()
		out.UnderPressure = minBytes > 0 && free < minBytes
	}
	out.Docker = r.dockerPass(ctx, cfg, true, false)
	if snapshot != nil && out.Docker.usageUnavailable() {
		snapshot.apply(&out, false)
	}
	return out, nil
}

func (r Runner) dockerRoot() string {
	if r.DockerRoot != "" {
		return r.DockerRoot
	}
	return DefaultDockerRoot
}
