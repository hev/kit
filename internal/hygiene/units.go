package hygiene

import (
	"errors"
	"regexp"
	"strings"
)

const (
	// SystemHelperPath is where the root-owned wrapper is installed.
	SystemHelperPath = "/usr/local/sbin/hev-hygiene-system"
	// SystemHevBinary is the root-owned hev binary the wrapper and timer run.
	SystemHevBinary = "/usr/local/bin/hev"
	// SystemConfigPath is the root configuration read by system hygiene.
	SystemConfigPath = "/root/.hev/config.toml"
	// DefaultSystemUser is the unprivileged account allowed to run the helper.
	DefaultSystemUser = "hev"
)

var systemUserPattern = regexp.MustCompile(`^[a-z_][a-z0-9_-]*$`)

// ValidateSystemUser accepts only plain POSIX-style login names.
func ValidateSystemUser(user string) error {
	if len(user) > 32 || !systemUserPattern.MatchString(user) {
		return errors.New("--user must match ^[a-z_][a-z0-9_-]*$ (at most 32 characters)")
	}
	return nil
}

// UnitFile is one install template emitted by `hev hygiene system-units`.
type UnitFile struct {
	Path    string `json:"path"`
	Mode    string `json:"mode"`
	Content string `json:"content"`
}

const wrapperTemplate = `#!/bin/sh
# hev-hygiene-system: fixed, root-owned entry point for hev system/Docker hygiene.
#
# Install as root:root mode 0755 at ` + SystemHelperPath + `.
# It accepts exactly:
#   run --json
#   run --dry-run --json
#   status --json
# and execs ` + SystemHevBinary + ` hygiene <verb> --system ... with a fixed
# environment. Anything else is refused.
#
# WARNING: never point this wrapper or a NOPASSWD sudoers rule at a
# user-writable binary such as ~/.local/bin/hev. Whoever can write that file
# would get root. ` + SystemHevBinary + ` must be owned by root and not group- or
# world-writable; this wrapper refuses to run it otherwise.
set -eu
PATH=/usr/sbin:/usr/bin:/sbin:/bin
HOME=/root
export PATH HOME
umask 077
HEV=` + SystemHevBinary + `

if [ -z "$(find "$HEV" -maxdepth 0 -type f -user root ! -perm /022 2>/dev/null)" ]; then
	echo "hev-hygiene-system: $HEV must be a root-owned file that only root can write" >&2
	exit 1
fi

case "$#:${1:-}:${2:-}:${3:-}" in
	"2:run:--json:")
		exec "$HEV" hygiene run --system --json
		;;
	"3:run:--dry-run:--json")
		exec "$HEV" hygiene run --system --dry-run --json
		;;
	"2:status:--json:")
		exec "$HEV" hygiene status --system --json
		;;
esac
echo "usage: hev-hygiene-system run [--dry-run] --json | status --json" >&2
exit 64
`

const sudoersTemplate = `# /etc/sudoers.d/hev-hygiene-system
# Lets {{USER}} run only the fixed hev system/Docker hygiene helper as root,
# with only the argument lists the helper accepts.
# Install as root:root mode 0440 and check with: visudo -cf <file>
# Never grant NOPASSWD on a user-writable binary such as ~/.local/bin/hev.
{{USER}} ALL=(root) NOPASSWD: ` + SystemHelperPath + ` run --json, ` + SystemHelperPath + ` run --dry-run --json, ` + SystemHelperPath + ` status --json
`

const serviceTemplate = `# /etc/systemd/system/hev-hygiene-system.service
# System hygiene reads [hygiene] from /root/.hev/config.toml.
[Unit]
Description=hev system/Docker hygiene pass (root)
After=docker.service
ConditionPathExists=` + SystemHevBinary + `

[Service]
Type=oneshot
User=root
Environment=HOME=/root
StateDirectory=hev
StateDirectoryMode=0755
ExecStart=` + SystemHevBinary + ` hygiene run --system
TimeoutStartSec=1h
Nice=10
IOSchedulingClass=idle
NoNewPrivileges=yes
PrivateTmp=yes
`

const timerTemplate = `# /etc/systemd/system/hev-hygiene-system.timer
[Unit]
Description=Run hev system/Docker hygiene every 4 hours

[Timer]
OnCalendar=*-*-* 00/4:00:00
RandomizedDelaySec=10min
Persistent=true
Unit=hev-hygiene-system.service

[Install]
WantedBy=timers.target
`

const systemConfigTemplate = `# Merge this section into an existing configuration.
[hygiene]
# Maximum time for each Docker disk usage query.
# docker_df_timeout = "2m"
# Optional prefixes for unused, nonpersistent named cache volumes.
# prune_volume_prefixes = ["buildx_buildkit_"]
# Optional registry containers. Disable all writers to registry storage before enabling GC.
# registry_gc_containers = ["layer-build-cache"]
`

// SystemUnits returns the reviewed Linux install templates for the system
// hygiene helper, sudoers rule, systemd units and root config.
func SystemUnits(user string) ([]UnitFile, error) {
	if err := ValidateSystemUser(user); err != nil {
		return nil, err
	}
	return []UnitFile{
		{Path: SystemHelperPath, Mode: "0755", Content: wrapperTemplate},
		{Path: "/etc/sudoers.d/hev-hygiene-system", Mode: "0440", Content: strings.ReplaceAll(sudoersTemplate, "{{USER}}", user)},
		{Path: "/etc/systemd/system/hev-hygiene-system.service", Mode: "0644", Content: serviceTemplate},
		{Path: "/etc/systemd/system/hev-hygiene-system.timer", Mode: "0644", Content: timerTemplate},
		{Path: SystemConfigPath, Mode: "0600", Content: systemConfigTemplate},
	}, nil
}
