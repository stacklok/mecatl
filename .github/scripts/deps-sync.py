#!/usr/bin/env python3
"""Synchronize Go workspace member go.mod and standalone go.sum metadata.

Runs `go work sync` to a fixed point (local replace chains can require more than
one pass to prune redundant indirects) and then downloads each workspace
module's standalone requirements with GOWORK=off so every member's go.sum has
both archive and `/go.mod` checksums for standalone (`GOWORK=off`) builds.
"""

from __future__ import annotations

import json
import os
from pathlib import Path
import subprocess
import sys

MAX_SYNC_PASSES = 10


def workspace_modules(workfile: Path, env: dict[str, str]) -> list[Path]:
    raw = subprocess.check_output(
        ["go", "work", "edit", "-json", str(workfile)],
        cwd=workfile.parent,
        env=env,
        text=True,
    )
    data = json.loads(raw)
    root = workfile.parent
    return [(root / entry["DiskPath"]).resolve() for entry in (data.get("Use") or [])]


def snapshot(workfile: Path, modules: list[Path]) -> dict[Path, bytes | None]:
    paths = [workfile]
    for module in modules:
        paths.append(module / "go.mod")
        paths.append(module / "go.sum")
    return {p: p.read_bytes() if p.exists() else None for p in paths}


def populate_standalone_sums(module: Path, env: dict[str, str]) -> None:
    standalone_env = dict(env, GOWORK="off")
    raw = subprocess.check_output(
        ["go", "-C", str(module), "mod", "edit", "-json"],
        env=standalone_env,
        text=True,
    )
    data = json.loads(raw)
    local_replaces = {
        (entry["Old"]["Path"], entry["Old"].get("Version", ""))
        for entry in (data.get("Replace") or [])
        if not entry["New"].get("Version")
    }
    requires = list(dict.fromkeys(
        entry["Path"]
        for entry in (data.get("Require") or [])
        if (entry["Path"], "") not in local_replaces
        and (entry["Path"], entry.get("Version", "")) not in local_replaces
    ))
    if requires:
        # Explicit module args populate both archive `h1:` and `/go.mod h1:`
        # entries (needed when go.mod was edited without updating go.sum).
        subprocess.run(
            ["go", "-C", str(module), "mod", "download", *requires],
            env=standalone_env,
            check=True,
        )
    # No-arg download also records any transitive `/go.mod h1:` entries needed
    # for unpruned (< go 1.17) dependencies in the standalone module graph.
    subprocess.run(
        ["go", "-C", str(module), "mod", "download"],
        env=standalone_env,
        check=True,
    )


def main(argv: list[str]) -> int:
    if len(argv) != 2:
        print(f"usage: {argv[0]} WORKFILE", file=sys.stderr)
        return 2
    workfile = Path(argv[1]).resolve()
    if not workfile.is_file():
        print(f"deps-sync: workfile not found: {workfile}", file=sys.stderr)
        return 1

    base_env = dict(os.environ)
    sync_env = dict(base_env, GOWORK=str(workfile))
    modules = workspace_modules(workfile, sync_env)

    before = snapshot(workfile, modules)
    for _ in range(MAX_SYNC_PASSES):
        subprocess.run(["go", "work", "sync"], cwd=workfile.parent, env=sync_env, check=True)
        after = snapshot(workfile, modules)
        if after == before:
            break
        before = after
    else:
        print(
            f"deps-sync: go work sync did not converge after {MAX_SYNC_PASSES} passes",
            file=sys.stderr,
        )
        return 1

    for module in modules:
        populate_standalone_sums(module, base_env)

    return 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv))
    except subprocess.CalledProcessError as err:
        sys.exit(err.returncode or 1)
