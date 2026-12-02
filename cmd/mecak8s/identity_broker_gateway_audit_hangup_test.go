//go:build unix

package main

import (
	"bytes"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stacklok/mecatl/internal/identitybroker"
)

// TestSIGHUPReopensTheGatewayAuditFile pins that after a tool renames the
// identity broker's audit files and sends mecak8s SIGHUP, the embedded
// gateway's next events start a new file at its path, and the broker's next
// records one at its own, while every earlier event stays whole in the
// renamed files.
func TestSIGHUPReopensTheGatewayAuditFile(t *testing.T) {
	d := serveDelegationsEditing(t, nil, "--enable-teams")
	bind, stop := auditReopenOnHangup(config{identityBrokerAuditFile: d.auditFile})
	defer stop()
	reopened := make(chan struct{}, 1)
	bind(func() {
		d.built.ReopenIdentityBrokerAudit()
		reopened <- struct{}{}
	})
	calls := func(a, b string) string {
		return `{"tool_calls":[` +
			`{"id":"` + a + `","name":"mcp__calendar__echo","args":{"a":1}},` +
			`{"id":"` + b + `","name":"mcp__calendar__echo","args":{"a":2}}]}`
	}
	d.writeScript(t, calls("call-a", "call-b"), scriptText, calls("call-c", "call-d"))
	promptApprovingAsks(t, d.api, d.alice, d.session, "go", nil)
	gateway := gatewayAuditFile(d.auditFile)
	// The gateway records a call once it has answered it, so wait for both
	// events before the rename.
	waitForGatewayToolCalls(t, gateway, 2)

	movedGateway, movedBroker := gateway+".1", d.auditFile+".1"
	for from, to := range map[string]string{gateway: movedGateway, d.auditFile: movedBroker} {
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	hangupAndWait(t, reopened)
	promptApprovingAsks(t, d.api, d.alice, d.session, "again", nil)
	// Close sends the records still queued and closes the gateway's file.
	d.built.Close()

	for file, want := range map[string]int{movedGateway: 2, gateway: 2} {
		if got := gatewayToolCalls(wholeAuditFile(t, file)); got != want {
			t.Errorf("%s holds %d gateway tool-call events, want %d", file, got, want)
		}
	}
	for file, want := range map[string]int{movedBroker: 2, d.auditFile: 2} {
		decisions := 0
		for _, ev := range wholeAuditFile(t, file) {
			if ev.Type == identitybroker.TypeToolDecision && ev.Outcome == "success" {
				decisions++
			}
		}
		if decisions != want {
			t.Errorf("%s holds %d call decisions, want %d", file, decisions, want)
		}
	}
}

// TestSIGHUPIsTakenWithOnlyTheGatewayAuditFile pins that SIGHUP reopens the
// audit files when only the gateway's file is set, the broker's records
// going to standard output.
func TestSIGHUPIsTakenWithOnlyTheGatewayAuditFile(t *testing.T) {
	bind, stop := auditReopenOnHangup(config{identityBrokerGatewayAuditFile: "/var/log/mecatl/audit-gateway.jsonl"})
	defer stop()
	reopened := make(chan struct{}, 1)
	bind(func() { reopened <- struct{}{} })
	// A SIGHUP not taken would end the test binary.
	hangupAndWait(t, reopened)
}

// hangupAndWait sends this process SIGHUP and waits for the bound reopen
// to signal reopened.
func hangupAndWait(t *testing.T, reopened <-chan struct{}) {
	t.Helper()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case <-reopened:
	case <-time.After(10 * time.Second):
		t.Fatal("SIGHUP did not reopen the audit files")
	}
}

// waitForGatewayToolCalls waits until the gateway's audit file at path holds
// n tool-call events.
func waitForGatewayToolCalls(t *testing.T, path string, n int) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for gatewayToolCalls(readAuditFile(t, path)) < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s did not reach %d gateway tool-call events", path, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// wholeAuditFile returns the events in the closed audit file at path,
// failing t unless every line in it is whole.
func wholeAuditFile(t *testing.T, path string) []auditLine {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != 0 && !bytes.HasSuffix(raw, []byte("\n")) {
		t.Fatalf("%s ends in a partial line", path)
	}
	return readAuditFile(t, path)
}
