//go:build ignore

// govulncheck-gate filters a govulncheck JSON stream against an accepted-risk
// allowlist and fails (exit non-zero) if any REACHABLE vulnerability is found
// whose OSV id is NOT allowlisted. It is the supply-chain CI gate for mecatl
// (issue #118).
//
// Why a wrapper: govulncheck has no native ignore/allowlist mechanism, and in
// its default text mode it exits non-zero on ANY finding — there is no way to
// accept a specific unfixable-upstream CVE without also masking new ones. So we
// run `govulncheck -format json` (which exits 0 even WITH findings — we parse
// the stream, we do NOT rely on its exit code) and apply the allowlist here.
//
// Reachability: a govulncheck `finding` message is REACHABLE when its call
// trace has a leaf function frame — i.e. trace[0].function != null. Findings
// without a function frame are module-level "you require a vulnerable module
// but no vulnerable symbol is called" notes; they are NOT a gate failure here
// (the same distinction govulncheck's "=== Symbol Results ===" draws).
//
// Fail-CLOSED: this program is a FILTER, not the runner. The caller pipes
// `govulncheck -format json ... | go run govulncheck-gate.go <allowlist...>`
// under `set -o pipefail`, so if govulncheck itself errors (build/network) the
// pipeline fails before this gate can pass vacuously. This program additionally
// fails on a malformed/empty JSON stream (no `config` preamble observed), so a
// truncated capture cannot be mistaken for "clean".
//
// Usage:
//
//	govulncheck -format json ./... | go run govulncheck-gate.go [-now YYYY-MM-DD] [OSV-ID:until=YYYY-MM-DD...]
//
// Args are time-boxed allowlist entries of accepted-risk OSV ids, each with a
// mandatory UTC expiry date (`:until=YYYY-MM-DD`). An entry is active while
// UTC today < until and FAILS the gate (exit 1) once UTC today >= until —
// whether still reachable or already resolved — so accepted risks cannot rot
// silently. Undated or malformed entries fail closed (exit 2). Pass NO args
// for a STRICT gate (the engine and library modules: any reachable vuln reds
// the build). See .github/workflows/ci.yml for the root allowlist rationale.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"
)

// message is the subset of a govulncheck JSON stream object we care about. The
// stream is a sequence of single-key objects: {"config":…} {"progress":…}
// {"osv":…} {"finding":…} …. We decode each and inspect only `config` (preamble
// presence ⇒ a well-formed stream) and `finding`.
type message struct {
	Config  *json.RawMessage `json:"config"`
	Finding *finding         `json:"finding"`
}

type finding struct {
	OSV   string  `json:"osv"`
	Trace []frame `json:"trace"`
}

type frame struct {
	Function string `json:"function"`
}

func main() {
	fs := flag.NewFlagSet("govulncheck-gate", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	nowFlag := fs.String("now", "", "override current UTC date (YYYY-MM-DD) for testing")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}

	today, err := parseToday(*nowFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "govulncheck-gate: %v\n", err)
		os.Exit(2)
	}

	allow, err := parseAllowlist(fs.Args())
	if err != nil {
		fmt.Fprintf(os.Stderr, "govulncheck-gate: %v\n", err)
		os.Exit(2)
	}

	reachable, sawConfig, err := scan(os.Stdin)
	if err != nil {
		fmt.Fprintf(os.Stderr, "govulncheck-gate: cannot parse govulncheck JSON: %v\n", err)
		os.Exit(2)
	}
	// Fail-closed on a stream with no config preamble: a healthy govulncheck
	// run always emits a `config` message first, so its absence means we got a
	// truncated/empty/error stream and must NOT report "clean".
	if !sawConfig {
		fmt.Fprintln(os.Stderr, "govulncheck-gate: no govulncheck `config` message in input — refusing to pass on a malformed/empty stream (fail-closed)")
		os.Exit(2)
	}

	os.Exit(report(reachable, allow, today))
}

func parseToday(raw string) (time.Time, error) {
	if raw == "" {
		y, m, d := time.Now().UTC().Date()
		return time.Date(y, m, d, 0, 0, 0, 0, time.UTC), nil
	}
	t, err := time.Parse(time.DateOnly, raw)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid -now date %q (want YYYY-MM-DD)", raw)
	}
	return t.UTC(), nil
}

func parseAllowlist(args []string) (map[string]time.Time, error) {
	allow := make(map[string]time.Time, len(args))
	for _, arg := range args {
		id, rawDate, ok := strings.Cut(arg, ":until=")
		if !ok || id == "" || rawDate == "" {
			return nil, fmt.Errorf("invalid allowlist entry %q: must use format OSV-ID:until=YYYY-MM-DD", arg)
		}
		until, err := time.Parse(time.DateOnly, rawDate)
		if err != nil {
			return nil, fmt.Errorf("invalid expiry date in allowlist entry %q: want YYYY-MM-DD", arg)
		}
		if _, dup := allow[id]; dup {
			return nil, fmt.Errorf("duplicate allowlist entry for %q", id)
		}
		allow[id] = until.UTC()
	}
	return allow, nil
}

// scan reads the govulncheck JSON stream and returns the set of REACHABLE OSV
// ids (those with at least one finding carrying a function-level trace frame),
// whether a config preamble was seen, and a decode error if the stream is
// malformed.
func scan(r io.Reader) (reachable map[string]bool, sawConfig bool, err error) {
	reachable = map[string]bool{}
	dec := json.NewDecoder(r)
	for {
		var m message
		if derr := dec.Decode(&m); derr != nil {
			if derr == io.EOF {
				break
			}
			return nil, sawConfig, derr
		}
		if m.Config != nil {
			sawConfig = true
		}
		if m.Finding != nil && isReachable(m.Finding) {
			reachable[m.Finding.OSV] = true
		}
	}
	return reachable, sawConfig, nil
}

// isReachable reports whether a finding has a leaf function frame
// (trace[0].function != null) — govulncheck's own reachability signal.
func isReachable(f *finding) bool {
	return len(f.Trace) > 0 && f.Trace[0].Function != ""
}

// report prints the human-readable gate result and returns the process exit
// code: 0 when every reachable id is covered by an active (non-expired)
// allowlist entry and no allowlist entry has expired; 1 when any NEW reachable
// id or EXPIRED allowlist entry remains. A STALE active allowlist entry
// (not yet expired, not observed reachable in this scan — e.g. a CVE that got
// fixed upstream and dropped out) is reported as a non-fatal WARNING so the
// dead entry can be pruned early; once expired, even a stale entry fails so it
// cannot rot in CI config.
func report(reachable map[string]bool, allow map[string]time.Time, today time.Time) int {
	var observedAllowed, newIDs, staleAllowed, expiredReachable, expiredStale []string
	for id, until := range allow {
		if !today.Before(until) {
			if reachable[id] {
				expiredReachable = append(expiredReachable, id)
			} else {
				expiredStale = append(expiredStale, id)
			}
			continue
		}
		if reachable[id] {
			observedAllowed = append(observedAllowed, id)
		} else {
			staleAllowed = append(staleAllowed, id)
		}
	}
	for id := range reachable {
		if _, ok := allow[id]; !ok {
			newIDs = append(newIDs, id)
		}
	}
	sort.Strings(observedAllowed)
	sort.Strings(newIDs)
	sort.Strings(staleAllowed)
	sort.Strings(expiredReachable)
	sort.Strings(expiredStale)

	if len(observedAllowed) > 0 {
		fmt.Println("govulncheck-gate: accepted-risk allowlisted vulnerabilities observed (reachable, explicitly accepted until expiry):")
		for _, id := range observedAllowed {
			until := allow[id]
			days := int(until.Sub(today).Hours() / 24)
			fmt.Printf("  - %s (allowlisted until %s, %dd remaining)\n", id, until.Format(time.DateOnly), days)
		}
	}

	if len(staleAllowed) > 0 {
		fmt.Println("govulncheck-gate: WARNING — allowlisted ids NOT reachable in this scan (stale? consider removing from the allowlist):")
		for _, id := range staleAllowed {
			fmt.Printf("  - %s (allowlisted until %s, not reachable)\n", id, allow[id].Format(time.DateOnly))
		}
	}

	failed := false
	if len(expiredReachable) > 0 || len(expiredStale) > 0 {
		failed = true
		fmt.Fprintln(os.Stderr, "govulncheck-gate: FAIL — EXPIRED allowlist entries:")
		for _, id := range expiredReachable {
			fmt.Fprintf(os.Stderr, "  - %s  (expired %s, still reachable — https://pkg.go.dev/vuln/%s)\n", id, allow[id].Format(time.DateOnly), id)
		}
		for _, id := range expiredStale {
			fmt.Fprintf(os.Stderr, "  - %s  (expired %s, no longer reachable — remove from allowlist)\n", id, allow[id].Format(time.DateOnly))
		}
		fmt.Fprintln(os.Stderr, "Re-evaluate whether an upstream fix is available, remove resolved entries, or renew with an updated expiry date and rationale in .github/workflows/ci.yml and Taskfile.yml.")
	}

	if len(newIDs) > 0 {
		failed = true
		fmt.Fprintln(os.Stderr, "govulncheck-gate: FAIL — NEW reachable vulnerabilities not on the allowlist:")
		for _, id := range newIDs {
			fmt.Fprintf(os.Stderr, "  - %s  (https://pkg.go.dev/vuln/%s)\n", id, id)
		}
		fmt.Fprintln(os.Stderr, "Fix the vulnerability (bump the dependency), or — only if there is no upstream fix and the risk is accepted — add OSV-ID:until=YYYY-MM-DD to the allowlist with a dated rationale in .github/workflows/ci.yml and Taskfile.yml.")
	}

	if failed {
		return 1
	}

	if len(observedAllowed) == 0 {
		fmt.Println("govulncheck-gate: PASS — no reachable vulnerabilities.")
	} else {
		fmt.Println("govulncheck-gate: PASS — only active accepted-risk allowlisted vulnerabilities are reachable.")
	}
	return 0
}
