package apicheck

import (
	"fmt"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
)

// kernel/ is a standalone module with its own golangci-lint config. These tests
// keep it a faithful copy of the shared baseline in the root config: everything
// that is not explicitly root-only or kernel-only must be identical in both
// files, so a linter, setting, or exclusion edited in one file fails until the
// other follows.

// Depguard rules present in both configs. Every other root rule is root-only;
// every other kernel rule must be a kernel-* rule.
var sharedDepguardRules = []string{"deprecated", "yaml-parser-imports"}

// The one kernel-* rule that stays in the root config: it forbids non-kernel
// code from importing kernel and so cannot live inside the kernel module.
const kernelIsolationRule = "kernel-module-isolation"

// kernelDepguardRules are the kernel-* allowlists that moved into
// kernel/.golangci.yml. The kernel config may add more; losing one fails.
var kernelDepguardRules = []string{
	"kernel-id", "kernel-codec", "kernel-contentid", "kernel-views", "kernel-value",
	"kernel-modelrequest", "kernel-modelrequest-format",
	"kernel-session", "kernel-session-format", "kernel-session-id",
	"kernel-history", "kernel-history-format",
	"kernel-resourcegroup", "kernel-resourcegroup-id", "kernel-groupstorage",
	"kernel-sessiongate", "kernel-modelexec", "kernel-modelresilience",
	"kernel-toolexec", "kernel-sessionruntime", "kernel-toolcatalog",
	"kernel-sessiondebug", "kernel-internal-summaryfmt",
	"kernel-adapter-history-conformance", "kernel-adapter-history-mem",
	"kernel-adapter-history-sqlite", "kernel-adapter-provider-providerhttp",
	"kernel-adapter-provider-anthropic", "kernel-adapter-provider-openai",
}

// Root-only forbidigo pattern (test-only RevokeGrant ban for a non-kernel API).
const rootOnlyForbidigoPattern = `\.RevokeGrant\b`

// Root-only linters.exclusions.rules, identified by their path. The kernel module
// has no such packages (or, for contracts/gen, no generated code).
var rootOnlyExclusionPaths = []string{
	"engine/adapter/fsconformance/",
	"engine/adapter/ledgerconformance/",
	"engine/adapter/memconformance/",
	"engine/adapter/storeconformance/",
	"engine/adapter/sourceconformance/",
	"engine/adapter/eventlogconformance/",
	"engine/adapter/leaseconformance/",
	"engine/adapter/scheduleconformance/",
	"internal/adapter/credentialstore/conformance/",
	".golangci.yml",
	"contracts/gen/",
}

// Root-only exclusion/formatter paths (root-module generated code).
const rootOnlyGlobalPath = "contracts/gen"

// The revive stutter exclusion names more types in the root config than the
// kernel module declares; the kernel copy is deliberately narrower.
const (
	rootStutterText   = `type name will be used as (session\.SessionID|tool\.ToolSpec|agent\.AgentMeta)`
	kernelStutterText = `type name will be used as session\.SessionID`
)

// The kernel-relative conformance exclusion. golangci-lint resolves
// linters.exclusions.rules[].path against the config file's directory, so it has
// no kernel/ prefix (depguard `files` globs match full paths and keep it).
const kernelConformanceExclusionPath = "adapter/history/conformance/"

func loadGolangciConfig(t *testing.T, repo, rel string) map[string]any {
	t.Helper()
	var cfg map[string]any
	if err := yaml.Unmarshal([]byte(readRepoFile(t, repo, rel)), &cfg); err != nil {
		t.Fatalf("parse %s: %v", rel, err)
	}
	return cfg
}

// subMap returns the map at m[keys...], failing the test if any step is missing.
func subMap(t *testing.T, cfg map[string]any, keys ...string) map[string]any {
	t.Helper()
	cur := cfg
	for i, k := range keys {
		next, ok := cur[k].(map[string]any)
		if !ok {
			t.Fatalf("config has no mapping at %s", strings.Join(keys[:i+1], "."))
		}
		cur = next
	}
	return cur
}

// subList returns the list at parent[key], failing the test if it is missing.
func subList(t *testing.T, parent map[string]any, key string) []any {
	t.Helper()
	list, ok := parent[key].([]any)
	if !ok {
		t.Fatalf("config has no list at %s", key)
	}
	return list
}

func depguardRules(t *testing.T, cfg map[string]any) map[string]any {
	t.Helper()
	return subMap(t, cfg, "linters", "settings", "depguard", "rules")
}

// exclusionRules returns the parsed linters.exclusions.rules entries.
func exclusionRules(t *testing.T, cfg map[string]any) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, raw := range subList(t, subMap(t, cfg, "linters", "exclusions"), "rules") {
		rule, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("exclusion rule is not a mapping: %v", raw)
		}
		out = append(out, rule)
	}
	return out
}

func exclusionRulePaths(t *testing.T, cfg map[string]any) []string {
	t.Helper()
	var paths []string
	for _, rule := range exclusionRules(t, cfg) {
		if p, ok := rule["path"].(string); ok {
			paths = append(paths, p)
		}
	}
	return paths
}

// removeDepguardRule deletes name from the depguard rules, failing if absent.
func removeDepguardRule(t *testing.T, cfg map[string]any, file, name string) {
	t.Helper()
	rules := depguardRules(t, cfg)
	if _, ok := rules[name]; !ok {
		t.Errorf("%s: stale subtraction entry: depguard rule %q not found", file, name)
		return
	}
	delete(rules, name)
}

// removeExclusionRule deletes the single exclusion rule with the given path.
func removeExclusionRule(t *testing.T, cfg map[string]any, file, path string) {
	t.Helper()
	excl := subMap(t, cfg, "linters", "exclusions")
	var kept []any
	found := 0
	for _, raw := range subList(t, excl, "rules") {
		if rule, _ := raw.(map[string]any); rule["path"] == path {
			found++
			continue
		}
		kept = append(kept, raw)
	}
	if found != 1 {
		t.Errorf("%s: stale subtraction entry: want exactly one exclusion rule with path %q, found %d", file, path, found)
		return
	}
	excl["rules"] = kept
}

// removePath deletes value from parent["paths"], failing if absent.
func removePath(t *testing.T, parent map[string]any, file, where, value string) {
	t.Helper()
	list := subList(t, parent, "paths")
	idx := slices.Index(list, any(value))
	if idx < 0 {
		t.Errorf("%s: stale subtraction entry: %s has no path %q", file, where, value)
		return
	}
	parent["paths"] = slices.Delete(list, idx, idx+1)
}

// rootOnlyDepguardNames lists the root rules that are neither shared nor kernel-*
// moved rules, i.e. everything the subtraction removes from the root config.
func rootOnlyDepguardNames(t *testing.T, cfg map[string]any) []string {
	t.Helper()
	var names []string
	for name := range depguardRules(t, cfg) {
		if !slices.Contains(sharedDepguardRules, name) {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// diffTrees appends one line per difference between a and b, rooted at path.
func diffTrees(path string, a, b any, out *[]string) {
	switch av := a.(type) {
	case map[string]any:
		bv, ok := b.(map[string]any)
		if !ok {
			*out = append(*out, fmt.Sprintf("%s: root-derived is a mapping, kernel is %T", path, b))
			return
		}
		keys := map[string]bool{}
		for k := range av {
			keys[k] = true
		}
		for k := range bv {
			keys[k] = true
		}
		sorted := make([]string, 0, len(keys))
		for k := range keys {
			sorted = append(sorted, k)
		}
		sort.Strings(sorted)
		for _, k := range sorted {
			sub := path + "." + k
			x, inA := av[k]
			y, inB := bv[k]
			switch {
			case !inA:
				*out = append(*out, sub+": only in kernel config")
			case !inB:
				*out = append(*out, sub+": only in root config")
			default:
				diffTrees(sub, x, y, out)
			}
		}
	case []any:
		bv, ok := b.([]any)
		if !ok || len(av) != len(bv) {
			*out = append(*out, fmt.Sprintf("%s: root-derived=%v kernel=%v", path, a, b))
			return
		}
		for i := range av {
			diffTrees(fmt.Sprintf("%s[%d]", path, i), av[i], bv[i], out)
		}
	default:
		if !reflect.DeepEqual(a, b) {
			*out = append(*out, fmt.Sprintf("%s: root=%v kernel=%v", path, a, b))
		}
	}
}

// TestGolangciKernelConfigParity asserts that the two configs separate cleanly
// (kernel-* rules and kernel exclusions live only in kernel/.golangci.yml, apart
// from kernel-module-isolation) and that, after subtracting the root-only and
// kernel-only items above, they are identical.
func TestGolangciKernelConfigParity(t *testing.T) {
	repo := repoRoot(t)
	const rootFile, kernelFile = ".golangci.yml", "kernel/.golangci.yml"
	root := loadGolangciConfig(t, repo, rootFile)
	kernel := loadGolangciConfig(t, repo, kernelFile)

	t.Run("separation", func(t *testing.T) {
		rootRules := depguardRules(t, root)
		if _, ok := rootRules[kernelIsolationRule]; !ok {
			t.Errorf("%s must keep depguard rule %q so non-kernel modules cannot import kernel", rootFile, kernelIsolationRule)
		}
		for name := range rootRules {
			if strings.HasPrefix(name, "kernel-") && name != kernelIsolationRule {
				t.Errorf("%s has depguard rule %q: kernel-* rules belong in %s", rootFile, name, kernelFile)
			}
		}
		for _, p := range exclusionRulePaths(t, root) {
			if strings.Contains(p, "kernel/") {
				t.Errorf("%s has exclusion path %q: kernel exclusions belong in %s", rootFile, p, kernelFile)
			}
		}

		kernelRules := depguardRules(t, kernel)
		if _, ok := kernelRules[kernelIsolationRule]; ok {
			t.Errorf("%s must not contain %q: it stays in %s", kernelFile, kernelIsolationRule, rootFile)
		}
		for _, name := range kernelDepguardRules {
			rule, ok := kernelRules[name].(map[string]any)
			if !ok {
				t.Errorf("%s is missing depguard rule %q", kernelFile, name)
				continue
			}
			if files, _ := rule["files"].([]any); len(files) == 0 {
				t.Errorf("%s rule %q has no files", kernelFile, name)
			}
			if rule["allow"] == nil && rule["deny"] == nil {
				t.Errorf("%s rule %q has neither allow nor deny", kernelFile, name)
			}
		}
		for name := range kernelRules {
			if !slices.Contains(sharedDepguardRules, name) && !strings.HasPrefix(name, "kernel-") {
				t.Errorf("%s has depguard rule %q: only shared and kernel-* rules belong here", kernelFile, name)
			}
		}
		kernelPaths := exclusionRulePaths(t, kernel)
		if !slices.Contains(kernelPaths, kernelConformanceExclusionPath) {
			t.Errorf("%s is missing exclusion path %q", kernelFile, kernelConformanceExclusionPath)
		}
		for _, p := range kernelPaths {
			if strings.Contains(p, "kernel/") {
				t.Errorf("%s exclusion path %q must be relative to the kernel directory", kernelFile, p)
			}
		}
	})

	// Subtract root-only items from the root config and kernel-only items from the
	// kernel config; what remains is the shared baseline and must match exactly.
	for _, name := range rootOnlyDepguardNames(t, root) {
		removeDepguardRule(t, root, rootFile, name)
	}
	for _, name := range sharedDepguardRules {
		if _, ok := depguardRules(t, kernel)[name]; !ok {
			t.Errorf("%s is missing shared depguard rule %q", kernelFile, name)
		}
	}

	forbid := subMap(t, root, "linters", "settings", "forbidigo")
	var keptForbid []any
	forbidFound := 0
	for _, raw := range subList(t, forbid, "forbid") {
		if entry, _ := raw.(map[string]any); entry["pattern"] == rootOnlyForbidigoPattern {
			forbidFound++
			continue
		}
		keptForbid = append(keptForbid, raw)
	}
	if forbidFound != 1 {
		t.Errorf("%s: stale subtraction entry: want one forbidigo pattern %q, found %d", rootFile, rootOnlyForbidigoPattern, forbidFound)
	}
	forbid["forbid"] = keptForbid

	for _, p := range rootOnlyExclusionPaths {
		removeExclusionRule(t, root, rootFile, p)
	}
	stutterFound := 0
	for _, rule := range exclusionRules(t, root) {
		if rule["text"] == rootStutterText {
			rule["text"] = kernelStutterText
			stutterFound++
		}
	}
	if stutterFound != 1 {
		t.Errorf("%s: stale subtraction entry: want one revive stutter exclusion with text %q, found %d", rootFile, rootStutterText, stutterFound)
	}
	removePath(t, subMap(t, root, "linters", "exclusions"), rootFile, "linters.exclusions", rootOnlyGlobalPath)
	removePath(t, subMap(t, root, "formatters", "exclusions"), rootFile, "formatters.exclusions", rootOnlyGlobalPath)

	var kernelNames []string
	for name := range depguardRules(t, kernel) {
		if strings.HasPrefix(name, "kernel-") {
			kernelNames = append(kernelNames, name)
		}
	}
	for _, name := range kernelNames {
		removeDepguardRule(t, kernel, kernelFile, name)
	}
	removeExclusionRule(t, kernel, kernelFile, kernelConformanceExclusionPath)

	if t.Failed() {
		return
	}
	if !reflect.DeepEqual(root, kernel) {
		var diffs []string
		diffTrees("", root, kernel, &diffs)
		t.Fatalf("%s and %s diverge outside their root-only/kernel-only items; keep the shared baseline in sync:\n  %s",
			rootFile, kernelFile, strings.Join(diffs, "\n  "))
	}
}
