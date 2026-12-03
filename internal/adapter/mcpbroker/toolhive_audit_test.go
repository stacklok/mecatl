package mcpbroker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stacklok/toolhive/pkg/audit"
	toolhiveauth "github.com/stacklok/toolhive/pkg/auth"
	"github.com/stacklok/toolhive/pkg/mcp/toolcalldetails"
)

// TestVMCPAuditRecordsNoContent pins the vMCP's audit to record no request
// or response content and no JSON-RPC error text, which ToolHive copies into
// the record when it detects application errors.
func TestVMCPAuditRecordsNoContent(t *testing.T) {
	c := vmcpAuditConfig(ToolHiveAudit{LogFile: "/var/log/mecatl/audit.jsonl"})
	if !c.Enabled || c.Component != "vmcp-server" || c.LogFile != "/var/log/mecatl/audit.jsonl" {
		t.Fatalf("audit config %+v", c)
	}
	if c.IncludeRequestData || c.IncludeResponseData || c.ShouldDetectApplicationErrors() {
		t.Fatalf("audit config records content: request %v, response %v, error text %v",
			c.IncludeRequestData, c.IncludeResponseData, c.ShouldDetectApplicationErrors())
	}
}

// TestGatewayTokenSubjects pins that the vMCP's audit subject enricher adds
// only the accepted gateway token's jti and its call entry's operation ID,
// and leaves out each value it cannot read rather than failing.
func TestGatewayTokenSubjects(t *testing.T) {
	callEntry := func() map[string]any {
		return map[string]any{
			"type": toolcalldetails.Type, "server": "calendar", "tool": "calendar.echo",
			"arguments_sha256": strings.Repeat("ab", 32), "operation_id": "op-1",
		}
	}
	listEntry := map[string]any{"type": toolcalldetails.Type, "server": "calendar", "method": "tools/list"}
	otherEntry := map[string]any{"type": "https://example.com/other", "operation_id": "op-other"}
	claims := func(details any) map[string]any {
		c := map[string]any{
			"iss": "https://as2.example", "sub": "alice", "client_id": "mecatl-broker", "exp": float64(1893456000), "jti": "tok-1",
			"act": map[string]any{"sub": "spiffe://mecatl.test/agent/ag_1"},
		}
		if details != nil {
			c["authorization_details"] = details
		}
		return c
	}
	withEntry := func(mutate func(map[string]any)) map[string]any {
		e := callEntry()
		mutate(e)
		return claims([]any{e})
	}
	// without and withJTI are a tool call's claims, which the call binding
	// cannot read: it needs iss, exp, and a jti without a NUL.
	without := func(claim string) map[string]any {
		c := claims([]any{callEntry()})
		delete(c, claim)
		return c
	}
	withJTI := func(jti string) map[string]any {
		c := claims([]any{callEntry()})
		c["jti"] = jti
		return c
	}
	both := map[string]string{subjectGatewayTokenJTI: "tok-1", subjectOperationID: "op-1"}
	jtiOnly := map[string]string{subjectGatewayTokenJTI: "tok-1"}
	for name, tc := range map[string]struct {
		claims map[string]any
		want   map[string]string
	}{
		"tool call":                      {claims([]any{callEntry()}), both},
		"call entry among other type":    {claims([]any{otherEntry, callEntry()}), both},
		"listing entry":                  {claims([]any{listEntry}), jtiOnly},
		"no authorization_details":       {claims(nil), jtiOnly},
		"details not an array":           {claims(callEntry()), jtiOnly},
		"details not objects":            {claims([]any{"op-1"}), jtiOnly},
		"call entry beside a non-object": {claims([]any{callEntry(), "op-2"}), jtiOnly},
		"no call entry":                  {claims([]any{otherEntry}), jtiOnly},
		"two call entries":               {claims([]any{callEntry(), callEntry()}), jtiOnly},
		"operation_id not a string":      {withEntry(func(e map[string]any) { e["operation_id"] = 7 }), jtiOnly},
		"no operation_id":                {withEntry(func(e map[string]any) { delete(e, "operation_id") }), jtiOnly},
		"no jti": {func() map[string]any {
			c := claims([]any{callEntry()})
			delete(c, "jti")
			return c
		}(), nil},
		"jti not a string": {func() map[string]any {
			c := claims([]any{callEntry()})
			c["jti"] = 42
			return c
		}(), nil},
		"entry the call binding refuses": {withEntry(func(e map[string]any) { e["arguments_sha256"] = "ab12" }), jtiOnly},
		"no iss":                         {without("iss"), jtiOnly},
		"no exp":                         {without("exp"), jtiOnly},
		"jti with a NUL":                 {withJTI("tok\x001"), map[string]string{subjectGatewayTokenJTI: "tok\x001"}},
		"neither":                        {map[string]any{"sub": "alice"}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			before, err := json.Marshal(tc.claims)
			if err != nil {
				t.Fatal(err)
			}
			identity := &toolhiveauth.Identity{
				PrincipalInfo: toolhiveauth.PrincipalInfo{Subject: "alice", Claims: tc.claims},
				Token:         "gateway-token-value",
			}
			got := gatewayTokenSubjects(toolhiveauth.WithIdentity(context.Background(), identity))
			if !maps.Equal(got, tc.want) {
				t.Fatalf("subjects %v, want %v", got, tc.want)
			}
			for _, v := range got {
				if v == identity.Token {
					t.Fatal("subjects carry the raw token")
				}
			}
			if after, _ := json.Marshal(tc.claims); string(after) != string(before) {
				t.Fatalf("the enricher changed the claims from %s to %s", before, after)
			}
		})
	}
	t.Run("no identity", func(t *testing.T) {
		if got := gatewayTokenSubjects(context.Background()); got != nil {
			t.Fatalf("subjects %v, want none", got)
		}
	})
}

// TestReopenAuditLogFile pins that ReopenAuditLogFile puts the vMCP's later
// audit events in a new file at its path after a rename, keeps the earlier
// ones in the renamed file, keeps the vMCP writing to that file when the new
// one cannot be opened, reports a file no auditor has open before Close,
// and does nothing without an audit log file or once Close closed it.
func TestReopenAuditLogFile(t *testing.T) {
	if err := (&Process{}).ReopenAuditLogFile(); err != nil {
		t.Fatalf("reopen without an audit log file: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "audit-gateway.jsonl")
	p := &Process{auditLogFile: path}
	if err := p.ReopenAuditLogFile(); !errors.Is(err, audit.ErrLogFileNotOpen) {
		t.Fatalf("reopen of a file no auditor has open before Close = %v, want ErrLogFileNotOpen", err)
	}
	w, err := (&audit.Config{LogFile: path}).GetLogWriter()
	if err != nil {
		t.Fatal(err)
	}
	write := func(line string) {
		t.Helper()
		if _, err := io.WriteString(w, line); err != nil {
			t.Fatal(err)
		}
	}
	write("{\"n\":1}\n")
	moved := path + ".1"
	if err := os.Rename(path, moved); err != nil {
		t.Fatal(err)
	}
	if err := p.ReopenAuditLogFile(); err != nil {
		t.Fatal(err)
	}
	write("{\"n\":2}\n")
	wantFiles := func(files map[string]string) {
		t.Helper()
		for file, want := range files {
			if b, err := os.ReadFile(file); err != nil || string(b) != want {
				t.Errorf("%s = %q, %v; want %q", file, b, err, want)
			}
		}
	}
	wantFiles(map[string]string{moved: "{\"n\":1}\n", path: "{\"n\":2}\n"})
	t.Cleanup(func() {
		// Close marks the process closed before it closes the vMCP's
		// auditors, which this writer stands in for.
		if err := p.Close(); err != nil {
			t.Error(err)
		}
		if err := w.(io.Closer).Close(); err != nil {
			t.Error(err)
		}
		if err := p.ReopenAuditLogFile(); err != nil {
			t.Errorf("reopen once Close closed the file: %v", err)
		}
	})
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("a read-only directory does not stop this user creating a file")
	}

	// A new file that cannot be opened leaves the vMCP on the file it has.
	if err := os.Rename(path, path+".2"); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := p.ReopenAuditLogFile(); err == nil {
		t.Fatal("reopen in a read-only directory succeeded")
	}
	write("{\"n\":3}\n")
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	wantFiles(map[string]string{path + ".2": "{\"n\":2}\n{\"n\":3}\n"})
}
