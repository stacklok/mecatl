#!/usr/bin/env python3
"""Build a reference host of a repository module as an outside consumer.

    consumer-check.py <execution|serverkit> [--siblings checkout|published] [--root DIR]

Creates a throwaway module outside github.com/stacklok/ with GOWORK=off and
replaces the target module (root for `execution`, serverkit/ for `serverkit`)
with the checkout. `--siblings` (or EXECUTION_CONSUMER_SIBLINGS /
SERVERKIT_CONSUMER_SIBLINGS; the flag wins) picks checkout (default, PR CI) or
published (release/publication); see docs/module-development.md for mode and
refusal semantics.

Exit codes: 0 pass, 1 refusal, 2 usage error. Needs Go module proxy access.
"""

from __future__ import annotations

import argparse
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
import json
import os
from pathlib import Path
import shlex
import shutil
import subprocess
import sys
import tempfile
from typing import Any, NoReturn, TextIO

PREFIX = "github.com/stacklok/mecatl"
SIBLING_PREFIX = PREFIX + "/"
ENGINE_MODULE = f"{PREFIX}/engine"
CONTRACTS_MODULE = f"{PREFIX}/contracts"
SERVERKIT_MODULE = f"{PREFIX}/serverkit"
MAX_SETTLE_PASSES = 5
SIBLING_MODES = ("checkout", "published")
DEFAULT_ROOT = Path(__file__).resolve().parents[2]

# Transitive root and contracts package closure allowed for the execution shim
# (depguard checks only direct imports of execution/*.go).
EXECUTION_SHIM = frozenset(
    {
        f"{PREFIX}/execution",
        f"{PREFIX}/internal/adapter/kubernetes",
        f"{PREFIX}/internal/adapter/kubernetes/client",
        f"{PREFIX}/internal/executor/client",
        f"{PREFIX}/contracts/gen/go/mecatl/execution/v1",
        f"{PREFIX}/contracts/gen/go/mecatl/executor/v1",
    }
)

# The serverkit reference host sits under testdata, so depguard never sees it.
SERVERKIT_IMPORTS = (
    SERVERKIT_MODULE,
    ENGINE_MODULE,
    CONTRACTS_MODULE,
    "google.golang.org/grpc",
    "google.golang.org/protobuf",
)

# Third-party module path prefixes the serverkit build closure must not reach. The
# root module is checked by exact path: its prefix covers every sibling.
SERVERKIT_FORBIDDEN = (
    "github.com/ngrok",
    "github.com/shirou/gopsutil",
    "k8s.io",
    "github.com/redis",
    "github.com/modelcontextprotocol",
    "github.com/stacklok/toolhive",
    "github.com/stacklok/toolhive-core",
)


@dataclass(frozen=True)
class CommandResult:
    returncode: int
    stdout: str
    stderr: str


Runner = Callable[..., CommandResult]


def default_runner(
    cmd: Sequence[str],
    cwd: Path,
    env: Mapping[str, str],
    merge_stderr: bool = False,
) -> CommandResult:
    proc = subprocess.run(
        list(cmd),
        cwd=cwd,
        env=dict(env),
        text=True,
        stdout=subprocess.PIPE,
        stderr=subprocess.STDOUT if merge_stderr else subprocess.PIPE,
    )
    return CommandResult(proc.returncode, proc.stdout, proc.stderr or "")


class Refusal(Exception):
    """A failed check; the message is the whole refusal line."""


def decode_json_stream(text: str) -> list[Any]:
    """Decodes concatenated JSON values, as `go list -json` prints them."""
    decoder = json.JSONDecoder()
    values: list[Any] = []
    pos = 0
    while True:
        while pos < len(text) and text[pos].isspace():
            pos += 1
        if pos >= len(text):
            return values
        value, pos = decoder.raw_decode(text, pos)
        values.append(value)


@dataclass(frozen=True)
class TargetConfig:
    name: str
    label: str
    env_var: str
    subdir: str  # the target module's directory under the root
    target_module: str
    gomod_name: str  # how messages refer to the target go.mod
    source_relpath: str
    host_module: str
    required_pins: tuple[str, ...]
    policy: Callable[["_Check"], None]
    forbid_target_replace: bool = False
    forbid_root_in_graph: bool = False
    allow_pruned_optional_pins: bool = False


class _Check:
    """One run: the commands it issues, its throwaway host and the module graph."""

    def __init__(
        self,
        cfg: TargetConfig,
        root: Path,
        siblings: str,
        env: Mapping[str, str],
        runner: Runner,
        stdout: TextIO,
        stderr: TextIO,
    ) -> None:
        self.cfg = cfg
        self.root = root
        self.siblings = siblings
        self.env = env
        self.runner = runner
        self.stdout = stdout
        self.stderr = stderr
        self.target_dir = root / cfg.subdir
        self.work = Path()
        self.tmp = Path()
        self.graph: list[dict[str, Any]] = []

    def log(self, message: str) -> None:
        print(message, file=self.stderr)

    def refuse(self, message: str) -> NoReturn:
        raise Refusal(f"{self.cfg.label}: {message}")

    def go(self, cmd: Sequence[str], cwd: Path, failure: str | None = None) -> CommandResult:
        result = self.runner(list(cmd), cwd, self.env)
        if result.returncode != 0:
            # Keep Go's own diagnostics in the CI log ahead of the refusal line.
            for text in (result.stdout, result.stderr):
                if text:
                    self.stderr.write(text if text.endswith("\n") else text + "\n")
            self.refuse(failure or f"{shlex.join(cmd)} failed")
        return result

    def go_json(self, cmd: Sequence[str], cwd: Path, failure: str | None = None) -> list[Any]:
        result = self.go(cmd, cwd, failure)
        try:
            return decode_json_stream(result.stdout)
        except ValueError as exc:
            self.refuse(f"{shlex.join(cmd)} printed unparseable JSON: {exc}")

    def replace_args(self, modules: Sequence[str]) -> list[str]:
        return [f"-replace={m}={self.root / m.removeprefix(SIBLING_PREFIX)}" for m in modules]

    def run(self) -> None:
        cfg = self.cfg
        gomod = cfg.gomod_name
        pins = self.read_pins()
        if self.siblings == "published":
            for mod, ver in pins.items():
                if ver == "v0.0.0":
                    self.refuse(
                        f"{gomod} pins {mod} at the unpublished placeholder v0.0.0; publish it first"
                    )

        with tempfile.TemporaryDirectory(prefix=f"{cfg.name}-consumer-") as tmp:
            self.tmp = Path(tmp)
            self.work = self.tmp / "host"
            self.work.mkdir()
            shutil.copyfile(self.root / cfg.source_relpath, self.work / "main.go")
            self.go(["go", "mod", "init", cfg.host_module], self.work)
            self.go(
                [
                    "go",
                    "mod",
                    "edit",
                    f"-require={cfg.target_module}@v0.0.0",
                    f"-replace={cfg.target_module}={self.target_dir}",
                ],
                self.work,
            )
            if self.siblings == "checkout":
                self.replace_with_checkout(pins)
            self.go(
                ["go", "mod", "tidy"],
                self.work,
                f"go mod tidy failed; {gomod} or its pins do not resolve for an outside host",
            )
            self.graph = self.go_json(["go", "list", "-m", "-json", "all"], self.work)
            self.check_graph(pins)
            cfg.policy(self)

    def read_pins(self) -> dict[str, str]:
        cfg = self.cfg
        gomod = cfg.gomod_name
        data = (self.go_json(["go", "mod", "edit", "-json"], self.target_dir) or [{}])[0]
        if cfg.forbid_target_replace and data.get("Replace"):
            self.refuse(f"{gomod} has a replace directive; the publication tool rejects it")
        pins = {
            entry["Path"]: entry.get("Version", "")
            for entry in data.get("Require") or []
            if entry["Path"].startswith(SIBLING_PREFIX)
        }
        for req in cfg.required_pins:
            if req not in pins:
                self.refuse(f"{gomod} does not require {req}")
        return pins

    def replace_with_checkout(self, pins: Mapping[str, str]) -> None:
        """Replaces before the tidy so the published pins are never resolved: first
        the target's pins, then whatever their go.mod files bring in, until nothing
        changes."""
        target = self.cfg.target_module
        pinned = [m for m in pins if m != target]
        if pinned:
            self.go(["go", "mod", "edit", *self.replace_args(pinned)], self.work)
        for pass_num in range(MAX_SETTLE_PASSES + 1):
            modules = self.go_json(
                ["go", "list", "-mod=mod", "-m", "-json", "all"],
                self.work,
                "the module graph does not resolve with the repository modules from the checkout",
            )
            to_replace = [
                m["Path"]
                for m in modules
                if m["Path"].startswith(SIBLING_PREFIX) and m["Path"] != target and not m.get("Replace")
            ]
            if not to_replace:
                return
            if pass_num == MAX_SETTLE_PASSES:
                self.refuse("replacing the repository modules with the checkout did not settle")
            self.go(["go", "mod", "edit", *self.replace_args(to_replace)], self.work)

    def check_graph(self, pins: Mapping[str, str]) -> None:
        cfg = self.cfg
        gomod = cfg.gomod_name
        by_path = {m["Path"]: m for m in self.graph}
        if cfg.forbid_root_in_graph and PREFIX in by_path:
            self.refuse(f"the host's module graph holds the root module {PREFIX}")
        if self.siblings == "checkout":
            for m in self.graph:
                if m["Path"].startswith(SIBLING_PREFIX) and m.get("Replace"):
                    self.log(f"{cfg.label}: checkout {m['Path']} => {m['Replace'].get('Path', '')}")
            return
        # The target module is replaced on purpose; no sibling may be.
        for m in self.graph:
            if m["Path"].startswith(SIBLING_PREFIX) and m["Path"] != cfg.target_module and m.get("Replace"):
                self.refuse(
                    f"the host replaced a repository sibling: {m['Path']} "
                    f"{m.get('Version', '')} => {m['Replace'].get('Path', '')}"
                )
        for mod, required in pins.items():
            selected = by_path.get(mod)
            if selected is None:
                # A pin absent from the host's pruned graph is skipped, except the required ones.
                if cfg.allow_pruned_optional_pins and mod not in cfg.required_pins:
                    continue
                self.refuse(f"the host's module graph does not hold {mod}")
            version = selected.get("Version", "")
            self.log(f"{cfg.label}: selected {mod} {version} ({gomod}: {required})")
            if version != required:
                self.refuse(f"the host selected {mod} {version}; {gomod} requires {required}")


def _execution_policy(check: _Check) -> None:
    check.go(["go", "build", "./..."], check.work)
    check.go(["go", "vet", "./..."], check.work)
    for pkg in check.go_json(["go", "list", "-deps", "-json", "."], check.work):
        if (pkg.get("Module") or {}).get("Path", "") not in (PREFIX, CONTRACTS_MODULE):
            continue
        import_path = pkg.get("ImportPath", "")
        if import_path not in EXECUTION_SHIM:
            check.refuse(f"execution shim closure reaches {import_path}; outside EXECUTION_SHIM allowlist")


def _serverkit_policy(check: _Check) -> None:
    label = check.cfg.label
    pkgs = check.go_json(["go", "list", "-json", "."], check.work)
    for imp in (pkgs[0] if pkgs else {}).get("Imports") or []:
        stdlib = "." not in imp.split("/", 1)[0]
        if not stdlib and not any(imp == p or imp.startswith(p + "/") for p in SERVERKIT_IMPORTS):
            check.refuse(
                f"the reference host imports {imp}; it may import only the serverkit, engine and "
                "contracts modules, gRPC, protobuf and the standard library"
            )
    check.go(["go", "vet", "./..."], check.work)

    closure: set[str] = set()
    for pkg in check.go_json(["go", "list", "-deps", "-json", "."], check.work):
        path = (pkg.get("Module") or {}).get("Path")
        if path:
            closure.add(path)
    if PREFIX in closure:
        check.refuse(f"the host's build closure holds the root module {PREFIX}")
    for mod in sorted(closure):
        if any(mod == bad or mod.startswith(bad + "/") for bad in SERVERKIT_FORBIDDEN):
            check.refuse(f"the host's build closure holds the forbidden module {mod}")
    check.log(f"{label}: {len(check.graph)} modules in the graph, {len(closure)} in the build closure")

    binary = check.tmp / "sessionhost"
    check.go(["go", "build", "-o", str(binary), "."], check.work)
    result = check.runner([str(binary)], check.work, check.env, merge_stderr=True)
    check.stdout.write(result.stdout)
    lines = result.stdout.splitlines()
    last = lines[-1] if lines else ""
    if result.returncode != 0 or last != "PASS":
        check.refuse(f"the reference host failed (exit {result.returncode}, last line: {last})")


TARGETS = {
    "execution": TargetConfig(
        name="execution",
        label="execution consumer",
        env_var="EXECUTION_CONSUMER_SIBLINGS",
        subdir="",
        target_module=PREFIX,
        gomod_name="the root go.mod",
        source_relpath="execution/testdata/consumer/main.go",
        host_module="example.test/consumer",
        required_pins=(ENGINE_MODULE, CONTRACTS_MODULE),
        policy=_execution_policy,
        allow_pruned_optional_pins=True,
    ),
    "serverkit": TargetConfig(
        name="serverkit",
        label="serverkit consumer",
        env_var="SERVERKIT_CONSUMER_SIBLINGS",
        subdir="serverkit",
        target_module=SERVERKIT_MODULE,
        gomod_name="serverkit/go.mod",
        source_relpath="serverkit/testdata/consumer/main.go",
        host_module="example.test/sessionhost",
        required_pins=(ENGINE_MODULE,),
        policy=_serverkit_policy,
        forbid_target_replace=True,
        forbid_root_in_graph=True,
    ),
}


def run_check(
    target_name: str,
    *,
    root: Path,
    siblings: str | None = None,
    env: Mapping[str, str] | None = None,
    runner: Runner = default_runner,
    stdout: TextIO | None = None,
    stderr: TextIO | None = None,
) -> int:
    cfg = TARGETS[target_name]
    stdout = sys.stdout if stdout is None else stdout
    stderr = sys.stderr if stderr is None else stderr
    base = os.environ if env is None else env
    if siblings is None:
        siblings = base.get(cfg.env_var) or "checkout"
    if siblings not in SIBLING_MODES:
        print(
            f"{cfg.label}: --siblings or {cfg.env_var} must be checkout or published, not {siblings}",
            file=stderr,
        )
        return 2
    goenv = {**base, "GOWORK": "off", "GOFLAGS": ""}
    try:
        _Check(cfg, Path(root).resolve(), siblings, goenv, runner, stdout, stderr).run()
    except Refusal as refusal:
        print(refusal, file=stderr)
        return 1
    return 0


def main(
    argv: Sequence[str] | None = None,
    *,
    env: Mapping[str, str] | None = None,
    runner: Runner = default_runner,
    stdout: TextIO | None = None,
    stderr: TextIO | None = None,
) -> int:
    parser = argparse.ArgumentParser(description="Builds a repository module's reference host as an outside consumer.")
    parser.add_argument("target", choices=sorted(TARGETS))
    parser.add_argument("--siblings", default=None, help="checkout (default) or published")
    parser.add_argument("--root", type=Path, default=DEFAULT_ROOT, help="repository root")
    args = parser.parse_args(argv)
    return run_check(
        args.target,
        root=args.root.resolve(),
        siblings=args.siblings,
        env=env,
        runner=runner,
        stdout=stdout,
        stderr=stderr,
    )


if __name__ == "__main__":
    sys.exit(main())
