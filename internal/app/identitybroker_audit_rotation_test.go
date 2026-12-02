package app

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// auditFileLines returns the lines of the identity broker's audit file at
// path and of its rotated files, failing on a line that is not one whole
// JSON record.
func auditFileLines(t *testing.T, path string) []auditEvent {
	t.Helper()
	ext := filepath.Ext(path)
	files, err := filepath.Glob(strings.TrimSuffix(path, ext) + "-[0-9][0-9][0-9][0-9]-*" + ext)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	var out []auditEvent
	for _, file := range append(files, path) {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) == 0 {
			continue
		}
		if raw[len(raw)-1] != '\n' {
			t.Fatalf("%s ends in a partial line", file)
		}
		for line := range strings.SplitSeq(strings.TrimSuffix(string(raw), "\n"), "\n") {
			var ev auditEvent
			if err := json.Unmarshal([]byte(line), &ev); err != nil {
				t.Fatalf("%s: line %.80q is not one JSON record: %v", file, line, err)
			}
			out = append(out, ev)
		}
	}
	return out
}

// TestAFailedAuditFileRotationIsRecordNotAccepted pins that a rotation of
// the identity broker's audit file that fails fails the record a call waits
// for as record_not_accepted, as any other failure of the destination does,
// and that records are whole across the rotations around it.
func TestAFailedAuditFileRotationIsRecordNotAccepted(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory this process cannot write to")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	// Every record rotates the file it would join.
	g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), func(cfg *Config) {
		cfg.IdentityBrokerAuditFile, cfg.IdentityBrokerAuditFileMaxBytes = path, 1
	})
	s, cred, _ := g.open(t)
	if _, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred)); err != nil {
		t.Fatalf("a call while the file rotates: %v", err)
	}

	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	auth, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred))
	wantBrokerError(t, err, identitybroker.CodeUnavailable, identitybroker.ReasonRecordNotAccepted)
	if auth.GatewayToken.Value() != "" {
		t.Fatal("a call whose decision the file could not take got a gateway token")
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	g.built.Close()
	decisions := 0
	for _, ev := range auditFileLines(t, path) {
		if ev.str("type") == identitybroker.TypeToolDecision && ev.str("outcome") == "success" {
			decisions++
		}
	}
	if decisions != 1 {
		t.Fatalf("%d successful decisions in the audit files, want only the call before the failed rotation", decisions)
	}
}

// TestReopenIdentityBrokerAuditFollowsARename pins that after a tool renames
// the identity broker's audit file, Built.ReopenIdentityBrokerAudit has the
// next record start a new file at the configured path, and the gateway's
// file is a separate one.
func TestReopenIdentityBrokerAuditFollowsARename(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "audit.jsonl")
	g := buildWithRealAS1(t, true, embeddedEntry(gatewayTestServer), func(cfg *Config) { cfg.IdentityBrokerAuditFile = path })
	s, cred, _ := g.open(t)
	moved := filepath.Join(dir, "audit.jsonl.1")
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	g.built.ReopenIdentityBrokerAudit()
	if _, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), g.call(s, cred)); err != nil {
		t.Fatal(err)
	}
	g.built.Close()
	if opens, decisions := readAudit(t, moved, identitybroker.TypeSessionOpen), readAudit(t, moved, identitybroker.TypeToolDecision); len(opens) != 1 || len(decisions) != 0 {
		t.Fatalf("renamed file holds %d session opens and %d decisions, want the session open before the reopen only", len(opens), len(decisions))
	}
	if decisions := readAudit(t, path, identitybroker.TypeToolDecision); len(decisions) != 1 {
		t.Fatalf("file at the path holds %d decisions, want the call's after the reopen", len(decisions))
	}
	if _, err := os.Stat(filepath.Join(dir, "audit-gateway.jsonl")); err != nil {
		t.Fatalf("the gateway's own audit file: %v", err)
	}
}

// TestIdentityBrokerAuditFileSettings pins the audit file settings an
// enabled broker refuses, and where the embedded gateway's events go.
func TestIdentityBrokerAuditFileSettings(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  Config
		want error
	}{
		"negative size":           {Config{IdentityBrokerAuditFile: "/a/audit.jsonl", IdentityBrokerAuditFileMaxBytes: -1}, errIdentityBrokerAuditRotationNegative},
		"negative backups":        {Config{IdentityBrokerAuditFile: "/a/audit.jsonl", IdentityBrokerAuditFileMaxBytes: 1, IdentityBrokerAuditFileMaxBackups: -1}, errIdentityBrokerAuditRotationNegative},
		"rotation without file":   {Config{IdentityBrokerAuditFileMaxBytes: 1}, errIdentityBrokerAuditRotationWithoutFile},
		"backups without size":    {Config{IdentityBrokerAuditFile: "/a/audit.jsonl", IdentityBrokerAuditFileMaxBackups: 2}, errIdentityBrokerAuditBackupsWithoutRotation},
		"relative file":           {Config{IdentityBrokerAuditFile: "audit.jsonl"}, errIdentityBrokerAuditFileNotAbsolute},
		"relative gateway file":   {Config{IdentityBrokerGatewayAuditFile: "gateway.jsonl"}, errIdentityBrokerGatewayAuditFileNotAbsolute},
		"gateway shares the file": {Config{IdentityBrokerAuditFile: "/a/audit.jsonl", IdentityBrokerGatewayAuditFile: "/a/./audit.jsonl"}, errIdentityBrokerGatewayAuditFileShared},
		"rotation":                {Config{IdentityBrokerAuditFile: "/a/audit.jsonl", IdentityBrokerAuditFileMaxBytes: 1, IdentityBrokerAuditFileMaxBackups: 2}, nil},
		"gateway file to stdout":  {Config{IdentityBrokerGatewayAuditFile: "/a/gateway.jsonl"}, nil},
	} {
		if err := checkIdentityBrokerAuditFiles(tc.cfg); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	for _, tc := range []struct {
		cfg  Config
		want string
	}{
		{Config{}, ""},
		{Config{IdentityBrokerAuditFile: "/var/log/mecatl/audit.jsonl"}, "/var/log/mecatl/audit-gateway.jsonl"},
		{Config{IdentityBrokerAuditFile: "/var/log/mecatl/audit"}, "/var/log/mecatl/audit-gateway"},
		{Config{IdentityBrokerAuditFile: "/var/log/mecatl/audit.jsonl", IdentityBrokerGatewayAuditFile: "/srv/gw.jsonl"}, "/srv/gw.jsonl"},
		{Config{IdentityBrokerGatewayAuditFile: "/srv/gw.jsonl"}, "/srv/gw.jsonl"},
	} {
		if got := identityBrokerGatewayAuditFile(tc.cfg); got != filepath.FromSlash(tc.want) {
			t.Errorf("gateway audit file of %+v = %q, want %q", tc.cfg, got, tc.want)
		}
	}
	// Refused with the broker off too, naming the broker as the cause.
	for _, tc := range []struct {
		cfg  Config
		want error
	}{
		{Config{IdentityBrokerGatewayAuditFile: "/a/gateway.jsonl"}, errIdentityBrokerGatewayAuditFileWithoutBroker},
		{Config{IdentityBrokerAuditFileMaxBytes: 1}, errIdentityBrokerAuditRotationWithoutBroker},
		{Config{IdentityBrokerAuditFileMaxBackups: 2}, errIdentityBrokerAuditRotationWithoutBroker},
	} {
		if err := checkIdentityBrokerOff(tc.cfg, as2SigningKey{}); !errors.Is(err, tc.want) {
			t.Errorf("checkIdentityBrokerOff(%+v) = %v, want %v", tc.cfg, err, tc.want)
		}
	}
}

// TestAGatewayAuditFileLinkedToTheBrokersIsRefused pins that a gateway
// audit file that is the broker's under another name, a symlink or a hard
// link, is refused when the broker's file is opened, as the same path is
// before.
func TestAGatewayAuditFileLinkedToTheBrokersIsRefused(t *testing.T) {
	dir := t.TempDir()
	broker := filepath.Join(dir, "audit.jsonl")
	if err := os.WriteFile(broker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	other := filepath.Join(dir, "other.jsonl")
	if err := os.WriteFile(other, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	type linkCase struct {
		gateway string
		want    error
	}
	cases := []linkCase{{other, nil}, {filepath.Join(dir, "absent.jsonl"), nil}}
	for name, mk := range map[string]func(oldname, newname string) error{"symlink.jsonl": os.Symlink, "hardlink.jsonl": os.Link} {
		path := filepath.Join(dir, name)
		if err := mk(broker, path); err != nil {
			t.Logf("%s: cannot link here: %v", name, err)
			continue
		}
		cases = append(cases, linkCase{path, errIdentityBrokerGatewayAuditFileShared})
	}
	for _, tc := range cases {
		audit, err := openIdentityBrokerAudit(Config{IdentityBrokerAuditFile: broker, IdentityBrokerGatewayAuditFile: tc.gateway}, identitybroker.Config{})
		if !errors.Is(err, tc.want) {
			t.Errorf("gateway file %s: %v, want %v", filepath.Base(tc.gateway), err, tc.want)
		}
		if err == nil {
			audit.close()
		}
	}
}

// TestReopenIdentityBrokerAuditReportsTheGateway pins that the reopen asks
// the broker's file to reopen, then reopens the gateway's, reporting a
// gateway file that cannot be reopened as a warning, and that without a
// bundled MCP broker it reopens the broker's file alone.
func TestReopenIdentityBrokerAuditReportsTheGateway(t *testing.T) {
	var order []string
	broker := func() { order = append(order, "broker") }
	gatewayErr := errors.New("open audit-gateway.jsonl: permission denied")
	diag := &lockedDiag{}
	reopenIdentityBrokerAudit(broker, func() error {
		order = append(order, "gateway")
		return gatewayErr
	}, diag)()
	if !slices.Equal(order, []string{"broker", "gateway"}) {
		t.Fatalf("reopened %v, want the broker's file then the gateway's", order)
	}
	warnings := diag.find("identity broker gateway audit file")
	if len(warnings) != 1 || diagArg(warnings[0], "err") != gatewayErr.Error() || diag.entries[0].level != port.LevelWarn {
		t.Fatalf("diagnostics %+v, want one warning naming the gateway's error", diag.entries)
	}

	order = nil
	reopenIdentityBrokerAudit(broker, nil, diag)()
	if !slices.Equal(order, []string{"broker"}) {
		t.Fatalf("reopened %v without a bundled MCP broker, want the broker's file alone", order)
	}
}
