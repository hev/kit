#!/usr/bin/env bash
set -euo pipefail
# All artifacts stay in the caller-provided scratch directory; no host mounts.
work=${1:?usage: build.sh SCRATCH_DIRECTORY}
if test -e "$work"; then echo "use a new scratch directory" >&2; exit 2; fi
mkdir -p "$work"
work=$(realpath "$work")
source_dir=${2:?asset directory}
# The static running release binary is the guest toolchain controller.
test -r /dev/kvm && test -w /dev/kvm || { echo 'blocked: grant hev read/write access to /dev/kvm (kvm group + new login or an administrator ACL)' >&2; exit 2; }
start=$(date +%s%N)
cp "${HEV_SANDBOX_BINARY:?static hev executable}" "$work/hev"
cp "$source_dir/guest.py" "$source_dir/init.sh" "$work/"
cat > "$work/Dockerfile" <<'DOCKER'
FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN apk add --no-cache git=2.49.1-r0 python3=3.12.16-r0 ca-certificates=20261020-r0 tmux=3.5a-r1 go=1.24.13-r0 nodejs=22.23.5-r0 npm=11.6.4-r0 && mkdir -p /run /root
RUN npm install -g @openai/codex@0.170.0 && rm -rf /root/.npm
COPY hev /usr/bin/hev
COPY guest.py /guest.py
COPY init.sh /init
RUN chmod 755 /init
DOCKER
tag="hev-sandbox-build-$$"
container=''
cleanup() {
  if test -n "$container"; then timeout 15 docker rm -f "$container" >/dev/null; fi
  timeout 15 docker image rm "$tag" >/dev/null || true
}
trap cleanup EXIT
timeout 180 docker build -t "$tag" "$work"
container=$(timeout 15 docker create "$tag")
mkdir -p "$work/rootfs"
timeout 30 docker export "$container" -o "$work/rootfs.tar"
tar --no-same-owner -xf "$work/rootfs.tar" -C "$work/rootfs"
truncate -s 2G "$work/rootfs.ext4"
timeout 30 /sbin/mkfs.ext4 -q -F -d "$work/rootfs" "$work/rootfs.ext4"
end=$(date +%s%N)
# Pinned upstream CI kernel; record checksum rather than silently choosing latest.
if test -n "${HEV_SANDBOX_PINNED_FROM:-}"; then
  cp "$HEV_SANDBOX_PINNED_FROM/vmlinux" "$work/vmlinux"
  cp "$HEV_SANDBOX_PINNED_FROM/firecracker" "$work/firecracker"
else
timeout 90 curl -fsSL --max-time 85 https://s3.amazonaws.com/spec.ccfc.min/firecracker-ci/v1.14/x86_64/vmlinux-6.1.155 -o "$work/vmlinux"
timeout 90 curl -fsSL --max-time 85 https://github.com/firecracker-microvm/firecracker/releases/download/v1.18.0/firecracker-v1.18.0-x86_64.tgz -o "$work/fc.tgz"
tar -xzf "$work/fc.tgz" -C "$work"
cp "$work/release-v1.18.0-x86_64/firecracker-v1.18.0-x86_64" "$work/firecracker"
fi
(cd "$work" && sha256sum -c <<'HASHES'
e41c7048bd2475e7e788153823fcb9166a7e0b78c4c443bd6446d015fa735f53  vmlinux
b33f46cd6d88834cf6a4f8d184f08f219809c636236bffd286d233a60602a2ba  firecracker
HASHES
)
python3 - "$work" "$start" "$end" <<'PY'
import hashlib,json,pathlib,subprocess,sys
p=pathlib.Path(sys.argv[1])
r={'rootfs_build_ms':(int(sys.argv[3])-int(sys.argv[2]))/1e6,'artifacts':{}}
r['guest_sources']={name:hashlib.file_digest((p/name).open('rb'),'sha256').hexdigest() for name in ['guest.py','init.sh']}
for name in ['hev','rootfs.ext4','vmlinux','firecracker']:
 f=p/name
 r['artifacts'][name]={'bytes':f.stat().st_size,'allocated_bytes':f.stat().st_blocks*512,'sha256':hashlib.file_digest(f.open('rb'),'sha256').hexdigest()}
(p/'build.json').write_text(json.dumps(r,indent=2)+'\n')
PY
