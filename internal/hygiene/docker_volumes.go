package hygiene

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	maxDockerVolumeRows        = 10
	maxDockerNameLen           = 255
	maxDockerRemovalCandidates = 4096
	dockerVolumeBatch          = 128
)

var (
	errDockerDFTimeout = errors.New("docker system df timed out")
	dockerSizeText     = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?[ ]*(B|[kKMGTPE]i?B)?([ ]*\([0-9]+(\.[0-9]+)?%\))?$`)
)

type DockerVolumeUsage struct {
	Name       string `json:"name"`
	SizeBytes  uint64 `json:"size_bytes"`
	Size       string `json:"size"`
	Links      int    `json:"links"`
	Persistent bool   `json:"persistent"`
}

func validDockerName(name string) bool {
	return len(name) <= maxDockerNameLen && dockerName.MatchString(name)
}

func hasDockerPrefix(name string, prefixes []string) bool {
	return slices.ContainsFunc(prefixes, func(prefix string) bool {
		return strings.HasPrefix(name, prefix)
	})
}

func safeDockerUsageType(value string) string {
	switch value {
	case "Images", "Containers", "Local Volumes", "Build Cache":
		return value
	}
	return "Unknown"
}

func safeDockerSize(value string) string {
	if len(value) <= 32 && dockerSizeText.MatchString(value) {
		return value
	}
	return ""
}

func (r Runner) dockerDFTimeout(cfg Config) time.Duration {
	if r.DockerTimeout > 0 {
		return r.DockerTimeout
	}
	if d, err := time.ParseDuration(cfg.DockerDFTimeout); err == nil {
		return d
	}
	return DefaultDockerDFTimeout
}

func (r Runner) topDockerVolumes(ctx context.Context, timeout time.Duration) ([]DockerVolumeUsage, error) {
	dfCtx, cancelDF := context.WithTimeout(ctx, timeout)
	defer cancelDF()
	out, err := r.systemExec(dfCtx, "docker", "system", "df", "-v")
	if errors.Is(dfCtx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) {
		return nil, errDockerDFTimeout
	}
	if err != nil || len(out) >= maxSystemOutput {
		return nil, errors.New("docker system df could not report volume usage")
	}
	rows, err := parseDockerVolumeUsage(out)
	if err != nil || len(rows) == 0 {
		return rows, err
	}

	query, cancel := context.WithTimeout(ctx, r.dockerTimeout())
	defer cancel()
	out, err = r.systemExec(query, "docker", "volume", "ls", "--filter", "label="+PersistentVolumeLabel, "--format", "{{.Name}}")
	if err != nil || len(out) >= maxSystemOutput {
		return nil, errors.New("docker could not report persistent volumes")
	}
	for line := range strings.SplitSeq(string(out), "\n") {
		name := strings.TrimSpace(line)
		for i := range rows {
			if rows[i].Name == name {
				rows[i].Persistent = true
			}
		}
	}
	return rows, nil
}

// Docker's verbose report groups local volumes between titled sections.
func parseDockerVolumeUsage(out []byte) ([]DockerVolumeUsage, error) {
	var rows []DockerVolumeUsage
	found := false
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if !found {
			found = line == "Local Volumes space usage:"
			continue
		}
		if strings.HasSuffix(line, "space usage:") {
			break
		}
		fields := strings.Fields(line)
		if len(fields) != 3 || !validDockerName(fields[0]) {
			continue
		}
		links, err := strconv.Atoi(fields[1])
		if err != nil || links < 0 || safeDockerSize(fields[2]) == "" {
			continue
		}
		row := DockerVolumeUsage{Name: fields[0], Links: links, Size: fields[2], SizeBytes: parseDockerSize(fields[2])}
		index, _ := slices.BinarySearchFunc(rows, row, func(a, b DockerVolumeUsage) int {
			switch {
			case a.SizeBytes > b.SizeBytes:
				return -1
			case a.SizeBytes < b.SizeBytes:
				return 1
			default:
				return strings.Compare(a.Name, b.Name)
			}
		})
		if index < maxDockerVolumeRows {
			if len(rows) == maxDockerVolumeRows {
				rows = rows[:maxDockerVolumeRows-1]
			}
			rows = slices.Insert(rows, index, row)
		}
	}
	if !found {
		return nil, errors.New("docker system df returned no volume section")
	}
	return rows, nil
}

// Emit only the name and a boolean so arbitrary label values cannot inject rows.
const danglingVolumeFormat = `{{json .Name}} {{eq (.Label "hev.persistent") "true"}}`

func (r Runner) prunePrefixedVolumes(ctx context.Context, cfg Config, dryRun bool, record func(DockerAction)) {
	if cfg.PruneUnlabeledNamedVolumes || len(cfg.PruneVolumePrefixes) == 0 {
		return
	}
	query, cancel := context.WithTimeout(ctx, r.dockerTimeout())
	out, err := r.systemExec(query, "docker", "volume", "ls", "--filter", "dangling=true", "--format", danglingVolumeFormat)
	cancel()
	const command = "docker volume rm"
	failure := DockerAction{Command: command, Action: "failed", Reason: "could not read unused volume list"}
	if err != nil || len(out) >= maxSystemOutput {
		record(failure)
		return
	}
	var names []string
	for line := range strings.SplitSeq(string(out), "\n") {
		if line == "" {
			continue
		}
		nameJSON, persistent, ok := strings.Cut(strings.TrimSuffix(line, "\r"), " ")
		var name string
		if !ok || json.Unmarshal([]byte(nameJSON), &name) != nil || !validDockerName(name) || (persistent != "true" && persistent != "false") {
			record(failure)
			return
		}
		if persistent == "false" && hasDockerPrefix(name, cfg.PruneVolumePrefixes) {
			names = append(names, name)
			if len(names) == maxDockerRemovalCandidates {
				break
			}
		}
	}
	pruneCtx, stop := context.WithTimeout(ctx, r.dockerPruneTimeout())
	defer stop()
	for batch := range slices.Chunk(names, dockerVolumeBatch) {
		// Docker refuses a non-forced removal if a container attached since listing.
		act := DockerAction{Command: command, VolumeCount: len(batch)}
		record(r.runDockerAction(pruneCtx, append([]string{"volume", "rm", "--"}, batch...), dryRun, act))
		if pruneCtx.Err() != nil {
			break
		}
	}
}

const registryStateFormat = "{{.Name}} {{.State.Running}}"

func (r Runner) collectRegistries(ctx context.Context, cfg Config, dryRun bool, record func(DockerAction)) {
	gcCtx, stop := context.WithTimeout(ctx, r.dockerPruneTimeout())
	defer stop()
	for _, name := range cfg.RegistryGCContainers {
		act := DockerAction{Command: "docker exec registry garbage-collect", ContainerNames: []string{name}}
		query, cancel := context.WithTimeout(gcCtx, r.dockerTimeout())
		out, err := r.systemExec(query, "docker", "container", "inspect", "--format", registryStateFormat, "--", name)
		cancel()
		if err != nil || strings.TrimSpace(string(out)) != "/"+name+" true" {
			act.Action, act.Reason = "skipped", "container is not running or could not be inspected"
			record(act)
			continue
		}
		record(r.runDockerAction(gcCtx, []string{"exec", name, "bin/registry", "garbage-collect", "--delete-untagged", "/etc/docker/registry/config.yml"}, dryRun, act))
	}
}
