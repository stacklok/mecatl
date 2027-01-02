#!/usr/bin/env python3
"""Offline tests for consumer-check.py: an injected runner records the go commands the
script issues and answers its queries, so no proxy or toolchain is needed. They pin
which repository modules each mode replaces with the checkout, that checkout mode
replaces them before the first tidy, that published mode replaces no sibling (the
target module excepted) and checks the pins, and every refusal."""

import importlib.util
import io
import json
import os
from pathlib import Path
import sys
import tempfile
import unittest
from unittest import mock


sys.dont_write_bytecode = True
SCRIPT = Path(__file__).resolve().with_name("consumer-check.py")
SPEC = importlib.util.spec_from_file_location("consumer_check", SCRIPT)
c = importlib.util.module_from_spec(SPEC)
sys.modules[SPEC.name] = c
SPEC.loader.exec_module(c)

P = c.PREFIX
ENGINE = c.ENGINE_MODULE
CONTRACTS = c.CONTRACTS_MODULE
SERVERKIT = c.SERVERKIT_MODULE
IDENTITYBROKER = f"{P}/identitybroker"
AGENTDEF = f"{P}/agentdef"
THIRDPARTY = "example.com/thirdparty"
GRPC = "google.golang.org/grpc"

EXECUTION_GOMOD = {
    "Module": {"Path": P},
    "Require": [
        {"Path": ENGINE, "Version": "v0.21.0"},
        {"Path": THIRDPARTY, "Version": "v1.0.0"},
        {"Path": f"{P}-lookalike", "Version": "v0.0.0"},
        {"Path": CONTRACTS, "Version": "v0.2.0"},
        {"Path": SERVERKIT, "Version": "v0.3.1"},
        {"Path": IDENTITYBROKER, "Version": "v0.1.0", "Indirect": True},
    ],
    # The root's own replace directives must not matter.
    "Replace": [
        {"Old": {"Path": ENGINE}, "New": {"Path": "./engine"}},
        {"Old": {"Path": CONTRACTS}, "New": {"Path": "./contracts"}},
    ],
}
SERVERKIT_GOMOD = {
    "Module": {"Path": SERVERKIT},
    "Require": [
        {"Path": ENGINE, "Version": "v0.21.0"},
        {"Path": THIRDPARTY, "Version": "v1.0.0"},
        {"Path": f"{P}-lookalike", "Version": "v0.0.0"},
        {"Path": CONTRACTS, "Version": "v0.2.0"},
        {"Path": GRPC, "Version": "v1.70.0"},
        {"Path": IDENTITYBROKER, "Version": "v0.1.0", "Indirect": True},
    ],
}
VERSIONS = {
    P: "v0.0.0",
    SERVERKIT: "v0.3.1",
    ENGINE: "v0.21.0",
    CONTRACTS: "v0.2.0",
    IDENTITYBROKER: "v0.1.0",
    AGENTDEF: "v0.1.0",
    THIRDPARTY: "v1.0.0",
    GRPC: "v1.70.0",
}
EXECUTION_DEPS = [
    ("", "context"),
    (P, f"{P}/execution"),
    (P, f"{P}/internal/adapter/kubernetes"),
    (P, f"{P}/internal/adapter/kubernetes/client"),
    (P, f"{P}/internal/executor/client"),
    (CONTRACTS, f"{P}/contracts/gen/go/mecatl/execution/v1"),
    (CONTRACTS, f"{P}/contracts/gen/go/mecatl/executor/v1"),
    (ENGINE, f"{P}/engine/session"),
    (GRPC, f"{GRPC}/codes"),
    ("example.test/consumer", "example.test/consumer"),
]
SERVERKIT_DEPS = [
    ("", "context"),
    ("example.test/sessionhost", "example.test/sessionhost"),
    (SERVERKIT, f"{SERVERKIT}/server"),
    (ENGINE, f"{ENGINE}/session"),
    (CONTRACTS, f"{CONTRACTS}/gen/go/mecatl/v1"),
    (GRPC, GRPC),
    ("google.golang.org/protobuf", "google.golang.org/protobuf/proto"),
]
SERVERKIT_IMPORTS = [
    "context",
    "fmt",
    f"{SERVERKIT}/server",
    f"{ENGINE}/session",
    f"{CONTRACTS}/gen/go/mecatl/v1",
    GRPC,
    f"{GRPC}/codes",
    "google.golang.org/protobuf/proto",
]


class FakeGo:
    """Records every command and answers the go queries the script makes."""

    def __init__(self, target):
        self.calls = []  # (cmd, cwd, env, merge_stderr)
        self.target = target
        execution = target == "execution"
        self.gomod = json.loads(json.dumps(EXECUTION_GOMOD if execution else SERVERKIT_GOMOD))
        self.host = "example.test/consumer" if execution else "example.test/sessionhost"
        self.target_module = P if execution else SERVERKIT
        self.versions = dict(VERSIONS)
        if not execution:
            self.versions[SERVERKIT] = "v0.0.0"  # the target, replaced by the checkout
        self.graph = [self.host, self.target_module, ENGINE, CONTRACTS, IDENTITYBROKER, AGENTDEF, THIRDPARTY]
        if execution:
            self.graph.append(SERVERKIT)
        else:
            self.graph.append(GRPC)
        self.deps = list(EXECUTION_DEPS if execution else SERVERKIT_DEPS)
        self.imports = list(SERVERKIT_IMPORTS)
        self.replaced = set()  # modules a go mod edit replaced so far
        self.stuck = set()  # modules the graph never marks replaced
        self.staged = {}  # module -> prerequisite module that must be replaced before it appears
        self.force_replace = {}  # module -> replacement path, whatever the edits say
        self.root_in_graph = False
        self.fail_on = None  # fail the first command starting with this text
        self.garbage_on = None  # print unparseable JSON for a command starting with this
        self.host_last = "PASS"
        self.host_output = None
        self.host_exit = 0

    @staticmethod
    def text(cmd):
        return " ".join(cmd)

    def _module(self, path):
        entry = {"Path": path}
        if path in self.versions and path != self.host:
            entry["Version"] = self.versions[path]
        if path in self.force_replace:
            entry["Replace"] = {"Path": self.force_replace[path]}
        elif path in self.replaced and path not in self.stuck:
            entry["Replace"] = {"Path": f"/checkout/{path.removeprefix(P).lstrip('/')}"}
        return entry

    def _modules(self):
        paths = [p for p in self.graph if p not in self.staged or self.staged[p] in self.replaced]
        if self.root_in_graph and P not in paths:
            paths.append(P)
        return "\n".join(json.dumps(self._module(p), indent=2) for p in paths)

    def __call__(self, cmd, cwd, env, merge_stderr=False):
        cmd = list(cmd)
        self.calls.append((cmd, Path(cwd), dict(env), merge_stderr))
        text = self.text(cmd)
        if self.fail_on and text.startswith(self.fail_on):
            return c.CommandResult(1, "partial stdout\n", f"boom from {text}\n")
        if self.garbage_on and text.startswith(self.garbage_on):
            return c.CommandResult(0, "{not json", "")
        if cmd[0] != "go":  # the built host
            out = f"step a: ok\n{self.host_last}\n" if self.host_output is None else self.host_output
            return c.CommandResult(self.host_exit, out, "")
        ok = lambda out="": c.CommandResult(0, out, "")  # noqa: E731
        if cmd[1:4] == ["mod", "edit", "-json"]:
            return ok(json.dumps(self.gomod, indent="\t"))
        if cmd[1:3] == ["mod", "edit"]:
            for arg in cmd[3:]:
                if arg.startswith("-replace="):
                    self.replaced.add(arg.removeprefix("-replace=").split("=", 1)[0])
            return ok()
        if cmd[1:] == ["list", "-mod=mod", "-m", "-json", "all"] or cmd[1:] == ["list", "-m", "-json", "all"]:
            return ok(self._modules())
        if cmd[1:] == ["list", "-json", "."]:
            return ok(json.dumps({"ImportPath": self.host, "Imports": self.imports}, indent=2))
        if cmd[1:] == ["list", "-deps", "-json", "."]:
            pkgs = []
            for module, pkg in self.deps:
                entry = {"ImportPath": pkg}
                if module:
                    entry["Module"] = {"Path": module}
                pkgs.append(json.dumps(entry, indent=2))
            return ok("\n".join(pkgs))
        return ok()  # mod init, mod tidy, build, vet

    # Lookups over the recorded calls.
    def texts(self):
        return [self.text(cmd) for cmd, *_ in self.calls]

    def first(self, needle):
        for i, text in enumerate(self.texts()):
            if needle in text:
                return i
        raise AssertionError(f"missing go call: {needle}\n" + "\n".join(self.texts()))

    def count(self, needle):
        return sum(needle in text for text in self.texts())

    def has(self, needle):
        return self.count(needle) > 0


class ConsumerCase:
    """Shared fixture; subclasses set TARGET."""

    TARGET = ""

    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name).resolve()
        self.repo = self.tmp / "repo"
        self.source = self.repo / self.TARGET / "testdata" / "consumer" / "main.go"
        self.source.parent.mkdir(parents=True)
        self.source.write_text("package main\n")
        self.fake = FakeGo(self.TARGET)
        self.out = io.StringIO()
        self.err = io.StringIO()

    def run_check(self, siblings=None, env=None, **kw):
        self.out.seek(0)
        self.out.truncate()
        self.err.seek(0)
        self.err.truncate()
        return c.run_check(
            self.TARGET,
            root=self.repo,
            siblings=siblings,
            env={} if env is None else env,
            runner=self.fake,
            stdout=self.out,
            stderr=self.err,
            **kw,
        )

    def ok(self, siblings=None, **kw):
        rc = self.run_check(siblings, **kw)
        self.assertEqual(rc, 0, self.debug())
        return rc

    def refused(self, needle, siblings=None, **kw):
        rc = self.run_check(siblings, **kw)
        self.assertEqual(rc, 1, self.debug())
        self.assertIn(needle, self.err.getvalue(), self.debug())

    def debug(self):
        return f"--- stderr\n{self.err.getvalue()}--- go calls\n" + "\n".join(self.fake.texts())

    def assertLogged(self, needle):
        self.assertTrue(self.fake.has(needle), f"missing go call: {needle}\n{self.debug()}")

    def assertNotLogged(self, needle):
        self.assertFalse(self.fake.has(needle), f"unexpected go call: {needle}\n{self.debug()}")

    def assertBefore(self, first, second):
        self.assertLess(self.fake.first(first), self.fake.first(second), self.debug())

    def replace(self, module):
        rel = module.removeprefix(c.SIBLING_PREFIX)
        return f"-replace={module}={self.repo}/{rel}"

    def drop_pin(self, module):
        self.fake.gomod["Require"] = [r for r in self.fake.gomod["Require"] if r["Path"] != module]

    def set_pin(self, module, version):
        for r in self.fake.gomod["Require"]:
            if r["Path"] == module:
                r["Version"] = version

    # Behaviour common to both targets.
    def test_go_env_on_every_go_call(self):
        base = {"GOWORK": "/some/go.work", "GOFLAGS": "-mod=vendor", "KEEP": "1"}
        for siblings in ("checkout", "published"):
            self.fake = FakeGo(self.TARGET)
            self.ok(siblings, env=base)
            self.assertTrue(self.fake.calls)
            for cmd, _, env, _ in self.fake.calls:
                self.assertEqual(env["GOWORK"], "off", cmd)
                self.assertEqual(env["GOFLAGS"], "", cmd)
                self.assertEqual(env["KEEP"], "1")
        self.assertEqual(base["GOFLAGS"], "-mod=vendor", "the caller's env is not modified")

    def test_default_env_is_os_environ(self):
        with mock.patch.dict(os.environ, {"GOFLAGS": "-mod=vendor", self.ENV_VAR: "published"}):
            rc = c.run_check(
                self.TARGET, root=self.repo, runner=self.fake, stdout=self.out, stderr=self.err
            )
        self.assertEqual(rc, 0, self.debug())
        self.assertNotLogged("-replace=" + ENGINE)
        self.assertEqual(self.fake.calls[0][2]["GOFLAGS"], "")

    def test_work_dir_is_a_cleaned_up_temp_dir(self):
        scratch = self.tmp / "scratch"
        scratch.mkdir()
        with mock.patch.object(tempfile, "tempdir", str(scratch)):
            self.ok()
        init = next(cwd for cmd, cwd, *_ in self.fake.calls if cmd[:3] == ["go", "mod", "init"])
        self.assertEqual(init.name, "host")
        self.assertEqual(init.parent.parent, scratch)
        self.assertTrue(init.parent.name.startswith(f"{self.TARGET}-consumer-"))
        self.assertEqual(list(scratch.iterdir()), [], "the throwaway host must be removed")
        self.assertEqual((init / "main.go").name, "main.go")

    def test_work_dir_is_cleaned_up_after_a_refusal(self):
        scratch = self.tmp / "scratch"
        scratch.mkdir()
        self.fake.fail_on = "go mod tidy"
        with mock.patch.object(tempfile, "tempdir", str(scratch)):
            self.refused("go mod tidy failed")
        self.assertEqual(list(scratch.iterdir()), [])

    def test_host_source_is_copied(self):
        self.source.write_text("package main // marker\n")
        copied = []
        original = self.fake.__call__

        def runner(cmd, cwd, env, merge_stderr=False):
            if cmd[:3] == ["go", "mod", "init"]:
                copied.append((Path(cwd) / "main.go").read_text())
            return original(cmd, cwd, env, merge_stderr)

        rc = c.run_check(self.TARGET, root=self.repo, env={}, runner=runner, stdout=self.out, stderr=self.err)
        self.assertEqual(rc, 0, self.debug())
        self.assertEqual(copied, ["package main // marker\n"])

    def test_checkout_mode_is_the_default_and_replaces_before_tidy(self):
        for siblings in (None, "checkout"):
            self.fake = FakeGo(self.TARGET)
            self.ok(siblings)
            for module in self.CHECKOUT_REPLACED:
                self.assertLogged(self.replace(module))
            self.assertLogged(f"go mod init {self.fake.host}")
            self.assertLogged(
                f"go mod edit -require={self.fake.target_module}@v0.0.0 "
                f"-replace={self.fake.target_module}={self.target_dir()}"
            )
            self.assertNotLogged("lookalike")
            self.assertNotLogged("thirdparty")
            self.assertNotLogged("-replace=google.golang.org")
            for module in self.PINNED:
                self.assertBefore(self.replace(module), "go list -mod=mod -m -json all")
            self.assertBefore(self.replace(AGENTDEF), "go mod tidy")
            self.assertBefore(self.replace(ENGINE), "go mod tidy")
            self.assertBefore("go mod tidy", "go list -m -json all")
            self.assertLogged("go list -mod=mod -m -json all")

    def test_target_module_is_replaced_once(self):
        self.ok()
        replaces = [
            arg
            for cmd, *_ in self.fake.calls
            for arg in cmd
            if arg.startswith(f"-replace={self.fake.target_module}=")
        ]
        self.assertEqual(replaces, [f"-replace={self.fake.target_module}={self.target_dir()}"])

    def test_checkout_logs_replaced_siblings(self):
        self.ok("checkout")
        self.assertIn(f"checkout {ENGINE} => /checkout/engine", self.err.getvalue())
        self.assertIn(f"checkout {AGENTDEF} => /checkout/agentdef", self.err.getvalue())
        self.assertNotIn("checkout example.com", self.err.getvalue())

    def test_checkout_unsettled_graph_is_refused_without_tidy(self):
        self.assertEqual(c.MAX_SETTLE_PASSES, 5)
        self.fake.stuck = {AGENTDEF}
        self.refused("replacing the repository modules with the checkout did not settle")
        self.assertNotLogged("go mod tidy")
        self.assertEqual(self.fake.count("list -mod=mod"), 6)

    def test_checkout_multi_pass_transitive_settlement(self):
        # Five chained transitive siblings settle on the 5th edit pass; a 6th refuses.
        chain = [f"{P}/hop{i}" for i in range(1, 7)]
        for limit, should_pass in ((5, True), (6, False)):
            self.fake = FakeGo(self.TARGET)
            self.fake.graph = [m for m in self.fake.graph if m != AGENTDEF] + chain[:limit]
            prev = ENGINE
            for mod in chain[:limit]:
                self.fake.staged[mod] = prev
                prev = mod
            if should_pass:
                self.ok("checkout")
                for mod in chain[:limit]:
                    self.assertBefore(self.replace(mod), "go mod tidy")
                self.assertEqual(self.fake.count("list -mod=mod"), 6)
            else:
                self.refused("replacing the repository modules with the checkout did not settle", "checkout")
                self.assertNotLogged("go mod tidy")
                self.assertEqual(self.fake.count("list -mod=mod"), 6)

    def test_checkout_unresolvable_graph_is_refused(self):
        self.fake.fail_on = "go list -mod=mod"
        self.refused("the module graph does not resolve with the repository modules from the checkout")
        self.assertNotLogged("go mod tidy")

    def test_checkout_accepts_a_placeholder_pin(self):
        self.set_pin(CONTRACTS, "v0.0.0")
        self.ok("checkout")
        self.assertLogged(self.replace(CONTRACTS))

    def test_published_replaces_no_sibling_and_logs_selected_pins(self):
        self.ok("published")
        self.assertNotLogged("list -mod=mod")
        replaces = [a for cmd, *_ in self.fake.calls for a in cmd if a.startswith("-replace=")]
        self.assertEqual(replaces, [f"-replace={self.fake.target_module}={self.target_dir()}"])
        for module in self.PINNED:
            self.assertIn(
                f"selected {module} {VERSIONS[module]} ({self.GOMOD}: {VERSIONS[module]})",
                self.err.getvalue(),
            )
        self.assertBefore("go mod tidy", "go list -m -json all")

    def test_published_selected_at_another_version_is_refused_before_vet(self):
        self.fake.versions[ENGINE] = "v0.20.0"
        self.refused(f"the host selected {ENGINE} v0.20.0; {self.GOMOD} requires v0.21.0", "published")
        self.assertNotLogged("go vet")
        self.assertNotLogged("go build")

    def test_published_replaced_sibling_is_refused(self):
        for module in (CONTRACTS, AGENTDEF):
            self.fake = FakeGo(self.TARGET)
            self.fake.force_replace = {module: f"/somewhere/{module.rsplit('/', 1)[1]}"}
            self.refused(
                f"the host replaced a repository sibling: {module} {VERSIONS[module]} => /somewhere/",
                "published",
            )
            self.assertNotLogged("go build")
            self.assertNotLogged("go vet")

    def test_published_placeholder_pin_is_refused_before_the_host(self):
        self.set_pin(CONTRACTS if self.TARGET == "execution" else ENGINE, "v0.0.0")
        module = CONTRACTS if self.TARGET == "execution" else ENGINE
        self.refused(f"{self.GOMOD} pins {module} at the unpublished placeholder v0.0.0", "published")
        self.assertNotLogged("go mod init")

    def test_missing_required_pin_is_refused_before_the_host(self):
        for mode in ("checkout", "published"):
            for module in self.REQUIRED:
                self.fake = FakeGo(self.TARGET)
                self.drop_pin(module)
                self.refused(f"{self.GOMOD} does not require {module}", mode)
                self.assertNotLogged("go mod init")

    def test_exact_root_and_lookalike_pins_are_not_siblings(self):
        self.fake.gomod["Require"].append({"Path": P, "Version": "v0.0.0"})
        self.ok("checkout")
        # Only the execution target's own edit replaces the root module.
        root_replaces = [a for cmd, *_ in self.fake.calls for a in cmd if a.startswith(f"-replace={P}=")]
        self.assertEqual(len(root_replaces), 1 if self.TARGET == "execution" else 0)
        self.assertNotLogged("lookalike")

    def test_failing_tidy_is_refused_in_both_modes(self):
        for mode in ("checkout", "published"):
            self.fake = FakeGo(self.TARGET)
            self.fake.fail_on = "go mod tidy"
            self.refused("go mod tidy failed", mode)
            self.assertNotLogged("go vet")
            self.assertNotLogged("go build")

    def test_go_diagnostics_are_forwarded_before_the_refusal(self):
        self.fake.fail_on = "go mod tidy"
        self.refused("go mod tidy failed")
        err = self.err.getvalue()
        self.assertIn("partial stdout", err)
        self.assertIn("boom from go mod tidy", err)
        self.assertLess(err.index("boom from"), err.index("go mod tidy failed"))

    def test_failing_init_or_edit_is_refused(self):
        for failing in ("go mod init", "go mod edit -require"):
            self.fake = FakeGo(self.TARGET)
            self.fake.fail_on = failing
            self.refused(f"{failing}", None)
            self.assertNotLogged("go mod tidy")

    def test_failing_go_mod_edit_json_is_refused(self):
        self.fake.fail_on = "go mod edit -json"
        self.refused("go mod edit -json failed")
        self.assertNotLogged("go mod init")

    def test_unparseable_json_is_refused_cleanly(self):
        for needle in ("go mod edit -json", "go list -m -json all"):
            self.fake = FakeGo(self.TARGET)
            self.fake.garbage_on = needle
            self.refused("printed unparseable JSON", "published")

    # CLI and env precedence.
    def test_unknown_mode_is_a_usage_error_before_any_go_call(self):
        for mode in ("local", "Published", " checkout"):
            for siblings, env in ((mode, {}), (None, {self.ENV_VAR: mode})):
                self.fake = FakeGo(self.TARGET)
                rc = self.run_check(siblings, env=env)
                self.assertEqual(rc, 2)
                self.assertIn(f"{self.ENV_VAR} must be checkout or published, not {mode}", self.err.getvalue())
                self.assertEqual(self.fake.calls, [])

    def test_empty_siblings_flag_is_a_usage_error(self):
        self.assertEqual(self.run_check("", env={self.ENV_VAR: "published"}), 2)
        self.assertEqual(self.fake.calls, [])

    def test_empty_env_var_defaults_to_checkout(self):
        self.ok(env={self.ENV_VAR: ""})
        self.assertLogged(self.replace(ENGINE))

    def test_env_var_selects_the_mode(self):
        self.ok(env={self.ENV_VAR: "published"})
        self.assertNotLogged(self.replace(ENGINE))

    def test_flag_overrides_the_env_var(self):
        self.ok("checkout", env={self.ENV_VAR: "published"})
        self.assertLogged(self.replace(ENGINE))
        self.fake = FakeGo(self.TARGET)
        self.ok("published", env={self.ENV_VAR: "checkout"})
        self.assertNotLogged(self.replace(ENGINE))
        # A valid flag masks an invalid env var.
        self.fake = FakeGo(self.TARGET)
        self.ok("published", env={self.ENV_VAR: "bogus"})

    def test_other_targets_env_var_is_ignored(self):
        other = "SERVERKIT_CONSUMER_SIBLINGS" if self.TARGET == "execution" else "EXECUTION_CONSUMER_SIBLINGS"
        self.ok(env={other: "bogus"})

    def test_main_parses_the_command_line(self):
        def main(*argv, env=None):
            self.fake = FakeGo(self.TARGET)
            return c.main(
                [self.TARGET, "--root", str(self.repo), *argv],
                env={} if env is None else env,
                runner=self.fake,
                stdout=self.out,
                stderr=self.err,
            )

        self.assertEqual(main(), 0, self.debug())
        self.assertLogged(self.replace(ENGINE))
        self.assertEqual(main("--siblings", "published"), 0, self.debug())
        self.assertNotLogged(self.replace(ENGINE))
        self.assertEqual(main("--siblings", "published", env={self.ENV_VAR: "checkout"}), 0)
        self.assertNotLogged(self.replace(ENGINE))
        self.assertEqual(main("--siblings", "local"), 2)
        self.assertEqual(self.fake.calls, [])
        self.assertEqual(main("--siblings", ""), 2)
        self.assertEqual(main(env={self.ENV_VAR: "local"}), 2)
        self.assertIn(f"{self.ENV_VAR} must be checkout or published, not local", self.err.getvalue())
        self.assertEqual(self.fake.calls, [])

    def test_main_resolves_the_root(self):
        os.makedirs(self.tmp / "link-parent")
        link = self.tmp / "link-parent" / "link"
        link.symlink_to(self.repo)
        self.fake = FakeGo(self.TARGET)
        rc = c.main([self.TARGET, "--root", str(link)], env={}, runner=self.fake, stdout=self.out, stderr=self.err)
        self.assertEqual(rc, 0, self.debug())
        self.assertLogged(f"-replace={self.fake.target_module}={self.target_dir()}")

    def target_dir(self):
        return self.repo / (self.TARGET if self.TARGET == "serverkit" else "")


class ExecutionTests(ConsumerCase, unittest.TestCase):
    TARGET = "execution"
    ENV_VAR = "EXECUTION_CONSUMER_SIBLINGS"
    GOMOD = "the root go.mod"
    REQUIRED = (ENGINE, CONTRACTS)
    PINNED = (ENGINE, CONTRACTS, SERVERKIT)
    CHECKOUT_REPLACED = (ENGINE, CONTRACTS, SERVERKIT, IDENTITYBROKER, AGENTDEF)

    def target_dir(self):
        return self.repo

    def test_checkout_builds_vets_and_checks_the_closure_after_tidy(self):
        self.ok("checkout")
        self.assertNotLogged("{{")
        self.assertBefore("go mod tidy", "go build ./...")
        self.assertBefore("go build ./...", "go vet ./...")
        self.assertBefore("go vet ./...", "go list -deps -json .")

    def test_published_checks_the_graph_before_building(self):
        self.ok("published")
        self.assertBefore("go list -m -json all", "go build ./...")
        self.assertLogged("go vet ./...")

    def test_published_target_replacement_is_allowed(self):
        self.ok("published")
        self.assertNotIn("replaced a repository sibling", self.err.getvalue())

    def test_published_skips_an_absent_optional_pin(self):
        self.fake.graph.remove(IDENTITYBROKER)
        self.ok("published")
        self.assertNotIn(f"selected {IDENTITYBROKER}", self.err.getvalue())
        self.fake.graph.remove(SERVERKIT)
        self.ok("published")

    def test_published_absent_required_pin_is_refused(self):
        for module in (ENGINE, CONTRACTS):
            self.fake = FakeGo("execution")
            self.fake.graph.remove(module)
            self.refused(f"the host's module graph does not hold {module}", "published")

    def test_published_optional_pin_skew_is_refused(self):
        self.fake.versions[SERVERKIT] = "v0.3.2"
        self.refused(f"the host selected {SERVERKIT} v0.3.2; the root go.mod requires v0.3.1", "published")

    def test_published_other_placeholder_pin_is_refused(self):
        self.set_pin(SERVERKIT, "v0.0.0")
        self.refused(f"pins {SERVERKIT} at the unpublished placeholder v0.0.0", "published")
        self.assertNotLogged("go mod init")

    def test_checkout_ignores_selected_version_skew(self):
        self.fake.versions[ENGINE] = "v0.20.0"
        self.ok("checkout")

    def test_failing_build_is_refused_before_vet(self):
        for mode in ("checkout", "published"):
            self.fake = FakeGo("execution")
            self.fake.fail_on = "go build ./..."
            self.refused("go build ./... failed", mode)
            self.assertNotLogged("go vet")

    def test_failing_vet_is_refused_before_the_closure_check(self):
        for mode in ("checkout", "published"):
            self.fake = FakeGo("execution")
            self.fake.fail_on = "go vet ./..."
            self.refused("go vet ./... failed", mode)
            self.assertNotLogged("go list -deps")

    def test_closure_outside_the_execution_shim_is_refused(self):
        bad_deps = (
            (P, f"{P}/internal/app"),
            (P, f"{P}/engine/session"),
            (CONTRACTS, f"{P}/contracts/gen/go/mecatl/v1"),
        )
        for mode in ("checkout", "published"):
            for module, pkg in bad_deps:
                self.fake = FakeGo("execution")
                self.fake.deps.append((module, pkg))
                self.refused(f"execution shim closure reaches {pkg}; outside EXECUTION_SHIM allowlist", mode)

    def test_closure_check_ignores_other_modules(self):
        self.fake.deps.append((ENGINE, f"{P}/engine/anything"))
        self.fake.deps.append((GRPC, f"{GRPC}/codes"))
        self.ok("checkout")

    def test_closure_allowlist_is_exact(self):
        self.fake.deps.append((P, f"{P}/execution/extra"))
        self.refused(f"execution shim closure reaches {P}/execution/extra", "checkout")

    def test_missing_closure_module_is_not_in_the_shim(self):
        self.fake.deps.append(("", "unsafe"))
        self.fake.deps.append((None, "runtime"))
        self.ok("checkout")


class ServerkitTests(ConsumerCase, unittest.TestCase):
    TARGET = "serverkit"
    ENV_VAR = "SERVERKIT_CONSUMER_SIBLINGS"
    GOMOD = "serverkit/go.mod"
    REQUIRED = (ENGINE,)
    PINNED = (ENGINE, CONTRACTS, IDENTITYBROKER)
    CHECKOUT_REPLACED = (ENGINE, CONTRACTS, IDENTITYBROKER, AGENTDEF)

    def test_checkout_builds_once_and_runs_the_host(self):
        self.ok("checkout")
        self.assertEqual(self.fake.count("go build"), 1)
        self.assertLogged("go build -o ")
        self.assertLogged("go vet ./...")
        self.assertNotLogged("{{")
        self.assertIn("serverkit consumer: 8 modules in the graph, 6 in the build closure", self.err.getvalue())
        self.assertEqual(self.out.getvalue().splitlines()[-1], "PASS")
        self.assertIn("step a: ok", self.out.getvalue())

    def test_host_binary_runs_in_the_work_dir_with_merged_stderr(self):
        self.ok()
        build = next(cmd for cmd, *_ in self.fake.calls if cmd[:3] == ["go", "build", "-o"])
        binary = next(call for call in self.fake.calls if call[0][0] != "go")
        self.assertEqual(binary[0], [build[3]])
        self.assertEqual(Path(build[3]).name, "sessionhost")
        self.assertEqual(binary[1].name, "host")
        self.assertTrue(binary[3])

    def test_order_imports_vet_closure_build(self):
        self.ok()
        self.assertBefore("go mod tidy", "go list -m -json all")
        self.assertBefore("go list -m -json all", "go list -json .")
        self.assertBefore("go list -json .", "go vet ./...")
        self.assertBefore("go vet ./...", "go list -deps -json .")
        self.assertBefore("go list -deps -json .", "go build -o")

    def test_published_pinned_sibling_absent_from_graph_is_refused(self):
        for module in (ENGINE, IDENTITYBROKER):
            self.fake = FakeGo("serverkit")
            self.fake.graph.remove(module)
            self.refused(f"the host's module graph does not hold {module}", "published")
            self.assertNotLogged("go build -o")

    def test_published_pin_skew_is_refused_before_vet_and_build(self):
        self.fake.versions[IDENTITYBROKER] = "v0.1.1"
        self.refused(f"the host selected {IDENTITYBROKER} v0.1.1; serverkit/go.mod requires v0.1.0", "published")
        self.assertNotLogged("go vet")
        self.assertNotLogged("go build -o")

    def test_published_replaced_pin_is_refused(self):
        self.fake.force_replace = {CONTRACTS: "/somewhere/contracts"}
        self.refused(f"the host replaced a repository sibling: {CONTRACTS} v0.2.0 => /somewhere/contracts", "published")
        self.assertNotLogged("go build -o")

    def test_published_passes_and_runs_the_host(self):
        self.ok("published")
        self.assertEqual(self.out.getvalue().splitlines()[-1], "PASS")

    def test_serverkit_gomod_replace_is_refused_before_the_host(self):
        self.fake.gomod["Replace"] = [{"Old": {"Path": ENGINE}, "New": {"Path": "../engine"}}]
        for mode in ("checkout", "published"):
            self.refused("serverkit/go.mod has a replace directive", mode)
            self.assertNotLogged("go mod init")

    def test_root_module_in_graph_is_refused_before_build(self):
        for mode in ("checkout", "published"):
            self.fake = FakeGo("serverkit")
            self.fake.root_in_graph = True
            self.refused(f"the host's module graph holds the root module {P}", mode)
            self.assertNotLogged("go build -o")

    def test_root_module_in_closure_is_refused_before_build(self):
        self.fake.deps.append((P, f"{P}/execution"))
        self.refused(f"the host's build closure holds the root module {P}")
        self.assertNotLogged("go build -o")

    def test_forbidden_modules_are_refused_before_build(self):
        for bad in (
            "k8s.io/api",
            "k8s.io",
            "github.com/stacklok/toolhive-core",
            "github.com/stacklok/toolhive",
            "github.com/ngrok/ngrok-go",
            "github.com/shirou/gopsutil/v4",
            "github.com/redis/go-redis/v9",
            "github.com/modelcontextprotocol/go-sdk",
        ):
            self.fake = FakeGo("serverkit")
            self.fake.deps.append((bad, f"{bad}/pkg"))
            self.refused(f"the host's build closure holds the forbidden module {bad}")
            self.assertNotLogged("go build -o")

    def test_lookalike_of_a_forbidden_module_is_allowed(self):
        self.fake.deps.append(("k8s.iox/api", "k8s.iox/api"))
        self.fake.deps.append(("github.com/stacklok/toolhive-other", "github.com/stacklok/toolhive-other"))
        self.ok()

    def test_disallowed_imports_are_refused_before_vet_and_build(self):
        for bad in (f"{P}/identitybroker/contract", f"{P}/sessionfake", "example.com/lib", P, f"{P}/engineer"):
            self.fake = FakeGo("serverkit")
            self.fake.imports.append(bad)
            self.refused(f"the reference host imports {bad}; it may import only")
            self.assertNotLogged("go vet")
            self.assertNotLogged("go build -o")

    def test_allowed_imports_are_accepted(self):
        self.fake.imports += [
            SERVERKIT,
            ENGINE,
            CONTRACTS,
            GRPC,
            "google.golang.org/protobuf",
            "net/http",
            "embed",
        ]
        self.ok()

    def test_failing_vet_is_refused_before_build(self):
        self.fake.fail_on = "go vet ./..."
        self.refused("go vet ./... failed")
        self.assertNotLogged("go build")

    def test_failing_build_is_refused(self):
        self.fake.fail_on = "go build -o"
        self.refused("go build -o")
        self.assertEqual(self.out.getvalue(), "")

    def test_host_whose_last_line_is_not_pass_is_refused(self):
        cases = [
            ("step a: ok\nFAIL\n", "FAIL"),
            ("PASS\nFAIL: x\n", "FAIL: x"),
            ("step a: ok\nPASSED\n", "PASSED"),
            ("step a: ok\nPASS \n", "PASS "),
        ]
        for output, last in cases:
            self.fake = FakeGo(self.TARGET)
            self.fake.host_output = output
            self.refused(f"the reference host failed (exit 0, last line: {last})")
            self.assertEqual(self.out.getvalue(), output)

    def test_host_exiting_non_zero_is_refused(self):
        self.fake.host_exit = 3
        self.refused("the reference host failed (exit 3, last line: PASS)")

    def test_host_with_no_output_is_refused(self):
        original = self.fake.__call__

        def runner(cmd, cwd, env, merge_stderr=False):
            if cmd[0] != "go":
                return c.CommandResult(0, "", "")
            return original(cmd, cwd, env, merge_stderr)

        rc = c.run_check(self.TARGET, root=self.repo, env={}, runner=runner, stdout=self.out, stderr=self.err)
        self.assertEqual(rc, 1)
        self.assertIn("the reference host failed (exit 0, last line: )", self.err.getvalue())


class DecodeJsonStreamTests(unittest.TestCase):
    def test_empty(self):
        self.assertEqual(c.decode_json_stream(""), [])
        self.assertEqual(c.decode_json_stream(" \n\t\n"), [])

    def test_single_pretty_object(self):
        text = '{\n  "Path": "a",\n  "Replace": {\n    "Path": "b"\n  }\n}\n'
        self.assertEqual(c.decode_json_stream(text), [{"Path": "a", "Replace": {"Path": "b"}}])

    def test_multiple_objects_with_whitespace(self):
        text = '\n{"a": 1}\n\n  {\n"b": 2\n}{"c": 3}\t\n'
        self.assertEqual(c.decode_json_stream(text), [{"a": 1}, {"b": 2}, {"c": 3}])

    def test_braces_in_strings(self):
        self.assertEqual(c.decode_json_stream('{"a": "}{"}{"b": "\\""}'), [{"a": "}{"}, {"b": '"'}])

    def test_invalid_json_raises_a_value_error(self):
        for text in ("{", '{"a": 1} garbage', "not json", '{"a": 1}{"b"'):
            with self.assertRaises(ValueError, msg=text):
                c.decode_json_stream(text)


class DefaultsTests(unittest.TestCase):
    def test_default_root_is_the_repository_root(self):
        self.assertEqual(c.DEFAULT_ROOT, Path(__file__).resolve().parents[2])
        self.assertTrue((c.DEFAULT_ROOT / ".github" / "scripts" / "consumer-check.py").is_file())

    def test_default_runner_captures_output(self):
        with tempfile.TemporaryDirectory() as tmp:
            script = "import os,sys;print('out');print('err',file=sys.stderr);print(os.environ['X']);sys.exit(3)"
            env = {**os.environ, "X": "1"}
            split = c.default_runner([sys.executable, "-c", script], Path(tmp), env)
            self.assertEqual((split.returncode, split.stdout, split.stderr), (3, "out\n1\n", "err\n"))
            merged = c.default_runner([sys.executable, "-c", script], Path(tmp), env, merge_stderr=True)
            self.assertEqual(merged.returncode, 3)
            self.assertEqual(sorted(merged.stdout.splitlines()), ["1", "err", "out"])
            self.assertEqual(merged.stderr, "")

    def test_unknown_target_is_rejected_by_the_cli(self):
        with mock.patch.object(sys, "stderr", io.StringIO()):
            with self.assertRaises(SystemExit) as cm:
                c.main(["bogus"])
        self.assertEqual(cm.exception.code, 2)

    def test_scripts_are_executable(self):
        for path in (SCRIPT, Path(__file__)):
            self.assertTrue(os.access(path, os.X_OK), path)


if __name__ == "__main__":
    unittest.main()
