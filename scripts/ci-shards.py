#!/usr/bin/env python3
"""Go test shards for CI (.github/workflows/ci.yml).

Every package `go list ./...` reports must land in exactly one shard, and
every shard must be run by ci.yml, so a new package can never drop out of
the race-enabled test run.

    python3 scripts/ci-shards.py list SHARD   # print the shard's packages
    python3 scripts/ci-shards.py check        # verify the partition and ci.yml
    NEEDS='${{ toJSON(needs) }}' python3 scripts/ci-shards.py needs JOB...
                                              # fail unless every JOB succeeded

Patterns use go's relative form: "." is the module root package and
"./a/..." matches a and every package under it.
"""

import json
import os
import re
import subprocess
import sys

# Order matters only for readability; a package matching the include
# patterns of two shards is an error, never a tie-break.
SHARDS = {
    # The CLI. One big package (cmd/hev), so it gets a runner to itself.
    "cmd": {"include": ["./cmd/..."], "exclude": []},
    # Intake is split by test name in CI. The other slow packages run together.
    "intake": {"include": ["./internal/intake/..."], "exclude": []},
    "internal-heavy": {
        "include": [
            "./internal/secrets/...",
            "./internal/dispatch/...",
            "./internal/daemon/...",
        ],
        "exclude": [],
    },
    # Everything else, listed by top-level directory so a new top-level
    # directory fails `check` instead of being silently skipped.
    "internal-rest": {
        "include": [".", "./internal/...", "./pkg/...", "./skills/...", "./spikes/longmemeval/adapter"],
        "exclude": [
            "./internal/intake/...",
            "./internal/secrets/...",
            "./internal/dispatch/...",
            "./internal/daemon/...",
        ],
    },
}

GO_LIST_TIMEOUT = 300


def matches(pattern, module, pkg):
    """Report whether a relative go pattern selects the import path pkg."""
    if pattern == ".":
        return pkg == module
    if not pattern.startswith("./"):
        raise ValueError(f"pattern must be relative: {pattern!r}")
    rel = pattern[2:]
    if rel.endswith("/..."):
        base = module + "/" + rel[: -len("/...")]
        return pkg == base or pkg.startswith(base + "/")
    return pkg == module + "/" + rel


def shard_packages(shard, module, packages):
    spec = SHARDS[shard] if isinstance(shard, str) else shard
    return [
        p
        for p in packages
        if any(matches(i, module, p) for i in spec["include"])
        and not any(matches(e, module, p) for e in spec["exclude"])
    ]


def partition_errors(shards, module, packages):
    """Return problems with the partition; empty means every package is in
    exactly one shard and every shard selects at least one package."""
    errors = []
    owners = {p: [] for p in packages}
    for name, spec in shards.items():
        selected = shard_packages(spec, module, packages)
        if not selected:
            errors.append(f"shard {name} selects no packages")
        for p in selected:
            owners[p].append(name)
    for p, names in owners.items():
        if not names:
            errors.append(f"package {p} is in no shard")
        elif len(names) > 1:
            errors.append(f"package {p} is in several shards: {', '.join(names)}")
    return errors


def workflow_errors(shards, workflow_text):
    """Every shard must be run by the workflow, either as a `- shard: NAME`
    matrix entry or a literal `ci-shards.py list NAME` call."""
    used = set(re.findall(r"ci-shards\.py list ([A-Za-z0-9_-]+)", workflow_text))
    used |= set(re.findall(r"^\s*-\s*shard:\s*([A-Za-z0-9_-]+)\s*$", workflow_text, re.M))
    errors = [f"shard {n} is not run by ci.yml" for n in shards if n not in used]
    errors += [f"ci.yml runs unknown shard {n}" for n in sorted(used - set(shards))]
    return errors + gate_errors(workflow_text) + gate_errors(workflow_text, "windows-inventory")


def gate_errors(workflow_text, gate_name="go"):
    """A required check must run always() and both need and check its jobs."""
    jobs_at = workflow_text.find("\njobs:\n")
    if jobs_at < 0:
        return ["ci.yml has no jobs"]
    body = workflow_text[jobs_at:]
    ids = re.findall(r"^  ([A-Za-z0-9_-]+):\s*$", body, re.M)
    if gate_name == "go":
        children = sorted(i for i in ids if i.startswith("go-"))
    else:
        children = ["windows-inventory-core", "windows-inventory-observer", "windows-secrets"]
    gate = re.search(rf"^  {gate_name}:\s*\n((?:(?:    .*)?\n)*)", body, re.M)
    if not gate:
        return [f"ci.yml has no job named {gate_name}"]
    block = gate.group(1)
    errors = []
    if not re.search(rf"^    name: {gate_name}\s*$", block, re.M):
        errors.append(f"job {gate_name} must keep the check name {gate_name}")
    if not re.search(r"^    if: always\(\)\s*$", block, re.M):
        errors.append(f"job {gate_name} must run if: always()")
    m = re.search(r"^    needs: \[([^\]]*)\]", block, re.M)
    needs = sorted(n.strip() for n in m.group(1).split(",") if n.strip()) if m else []
    if needs != children:
        errors.append(f"job {gate_name} needs {needs}, want {children}")
    m = re.search(r"ci-shards\.py needs ([^\n]+)", block)
    checked = sorted(m.group(1).split()) if m else []
    if checked != children:
        errors.append(f"job {gate_name} checks {checked}, want {children}")
    return errors


def needs_errors(needs, expected):
    """A required check's verdict on its needed jobs (GitHub's `needs` context):
    every expected job must be present and have succeeded. Failed,
    cancelled and skipped all fail."""
    errors = [f"{name}: not in needs" for name in expected if name not in needs]
    for name in sorted(needs):
        result = (needs[name] or {}).get("result")
        if result != "success":
            errors.append(f"{name}: {result}")
    return errors


def go_list(root):
    def run(*args):
        return subprocess.run(
            ["go", "list", *args],
            cwd=root,
            check=True,
            capture_output=True,
            text=True,
            timeout=GO_LIST_TIMEOUT,
        ).stdout

    module = run("-m").strip()
    packages = [line for line in run("./...").splitlines() if line]
    return module, packages


def main(argv):
    root = os.path.dirname(os.path.dirname(os.path.abspath(__file__)))
    if len(argv) == 2 and argv[0] == "list" and argv[1] in SHARDS:
        module, packages = go_list(root)
        selected = shard_packages(argv[1], module, packages)
        if not selected:
            print(f"shard {argv[1]} selects no packages", file=sys.stderr)
            return 1
        print("\n".join(selected))
        return 0
    if len(argv) >= 2 and argv[0] == "needs":
        try:
            needs = json.loads(os.environ.get("NEEDS", ""))
        except ValueError:
            print("::error::NEEDS is not the JSON needs context")
            return 1
        errors = needs_errors(needs, argv[1:])
        for e in errors:
            print(f"::error::{e}")
        if errors:
            return 1
        print("all required jobs succeeded: " + ", ".join(sorted(needs)))
        return 0
    if argv == ["check"]:
        module, packages = go_list(root)
        with open(os.path.join(root, ".github", "workflows", "ci.yml")) as f:
            workflow = f.read()
        errors = partition_errors(SHARDS, module, packages) + workflow_errors(SHARDS, workflow)
        for e in errors:
            print(f"::error::{e}")
        if errors:
            return 1
        for name in SHARDS:
            print(f"{name}: {len(shard_packages(name, module, packages))} packages")
        print(f"all {len(packages)} packages covered exactly once")
        return 0
    print(f"usage: ci-shards.py list {{{','.join(SHARDS)}}} | check | needs JOB...", file=sys.stderr)
    return 2


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
