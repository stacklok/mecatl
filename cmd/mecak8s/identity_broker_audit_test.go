package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stacklok/toolhive-core/audit"
)

// auditLine is one audit event as the toolhive-core logger wrote it, with
// the fields the tests read.
type auditLine struct {
	AuditID   string            `json:"audit_id"`
	Type      string            `json:"type"`
	Outcome   string            `json:"outcome"`
	Component string            `json:"component"`
	Subjects  map[string]string `json:"subjects"`
	Target    map[string]string `json:"target"`
	Metadata  struct {
		Extra map[string]any `json:"extra"`
	} `json:"metadata"`
	Data struct {
		Lineage struct {
			ParentRecord       string `json:"parent_record"`
			Parent             string `json:"parent_spiffe_id"`
			Run                string `json:"run"`
			Delegation         string `json:"delegation"`
			RegistrationRecord string `json:"registration_record"`
			DelegationRecord   string `json:"delegation_record"`
			HostSessionID      string `json:"host_session_id"`
			// The stand-in marks; nil when the record leaves them out.
			StandInParent        *bool `json:"stand_in_parent"`
			StandInDelegatingRun *bool `json:"stand_in_delegating_run"`
		} `json:"lineage"`
		GatewayToken struct {
			ID string `json:"jti"`
		} `json:"gateway_token"`
		DecisionRecord string `json:"decision_record"`
		SourceJTI      string `json:"source_jti"`
		Kind           string `json:"kind"`
		AccessToken    struct {
			ID string `json:"jti"`
		} `json:"access_token"`
		APIRequest      string `json:"api_request"`
		TranscriptPoint struct {
			ToolCallID string `json:"tool_call_id"`
			Provenance string `json:"provenance"`
		} `json:"transcript_point"`
		Incarnation string `json:"incarnation"`
		Code        string `json:"code"`
		Mismatch    string `json:"mismatch"`
		Cause       string `json:"cause"`
		Provenance  string `json:"provenance"`
		// Ceiling is a tool decision's: the ceiling the call was checked
		// against.
		Ceiling string `json:"ceiling"`
		// GrantRecord and RevokeRecord are a revocation's: the grant it
		// ended, and the revocation that dropped it before a deletion.
		GrantRecord  string `json:"grant_record"`
		RevokeRecord string `json:"revoke_record"`
		// Schedule is a broker session's schedule; nil for one opened for a
		// user.
		Schedule *struct {
			ScheduleID string `json:"schedule_id"`
			Setup      bool   `json:"setup"`
			Trigger    string `json:"trigger"`
		} `json:"schedule"`
	} `json:"data"`
	Delegation json.RawMessage `json:"delegation"`
}

// extra returns the event's Metadata.Extra value for key, as text.
func (e auditLine) extra(key string) string {
	s, _ := e.Metadata.Extra[key].(string)
	return s
}

// credentialShape matches a JWT (three base64url segments starting with a
// JSON header) or an opaque OAuth token of ToolHive's authorization
// servers (ory_at_, ory_rt_, ory_ac_).
var credentialShape = regexp.MustCompile(`eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.|ory_(at|rt|ac)_[A-Za-z0-9_-]{8,}`)

// gatewayAuditFile is the embedded gateway's audit file beside the identity
// broker's audit file path, an audit.jsonl, when
// --identity-broker-gateway-audit-file is unset: audit-gateway.jsonl, as
// the operator docs name it.
func gatewayAuditFile(path string) string {
	return filepath.Join(filepath.Dir(path), "audit-gateway.jsonl")
}

// gatewayToolCalls counts the gateway's tool-call events in events.
func gatewayToolCalls(events []auditLine) int {
	n := 0
	for _, ev := range events {
		if ev.Component == "vmcp-server" && ev.Type == "mcp_tool_call" {
			n++
		}
	}
	return n
}

// readAuditFile returns the events in the audit file path, oldest first. It
// leaves out a last line still being written, so it can be read while
// records are queued.
func readAuditFile(t *testing.T, path string) []auditLine {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read the audit file: %v", err)
	}
	raw = raw[:bytes.LastIndexByte(raw, '\n')+1]
	var out []auditLine
	sc := bufio.NewScanner(bytes.NewReader(raw))
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var ev auditLine
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("audit line %q is not JSON: %v", sc.Text(), err)
		}
		out = append(out, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// delegationChainJSON returns the delegation chain toolhive-core logs for a
// token's act claim, as its JSON slog output writes it.
func delegationChainJSON(t *testing.T, act any) string {
	t.Helper()
	var buf bytes.Buffer
	slog.New(slog.NewJSONHandler(&buf, nil)).Info("x", "delegation", audit.ParseDelegationChain(act, 0))
	var line struct {
		Delegation json.RawMessage `json:"delegation"`
	}
	if err := json.Unmarshal(buf.Bytes(), &line); err != nil {
		t.Fatal(err)
	}
	return string(line.Delegation)
}
