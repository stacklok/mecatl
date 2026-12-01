package main

import (
	"bytes"
	"strings"
	"testing"
)

const (
	devToken   = "provider-token-for-dev-AAAAAAdev001"
	otherToken = "provider-token-for-other-BBBBBoth002"
)

var canned = struct{ issued, calls, log string }{
	issued: `[{"username":"dev","access_token":"` + devToken + `"},{"username":"other","access_token":"` + otherToken + `"}]`,
	calls:  `[{"authorization":"Bearer ` + otherToken + `","tool":"echo"},{"authorization":"Bearer ` + devToken + `","tool":"echo"}]`,
	log: `time=2026-11-30T21:30:03.070Z level=INFO msg="audit middleware enabled for MCP endpoints"
{"time":"2026-11-30T21:31:00Z","level":"INFO+2","msg":"audit_event","audit_id":"a1","type":"mecatl_session_open","logged_at":"2026-11-30T21:31:00Z","outcome":"success","component":"mecatl-broker","subjects":{"owner_id":"dex-dev"},"data":{"version":"1"}}
{"time":"2026-11-30T21:31:01Z","level":"INFO+2","msg":"audit_event","audit_id":"a2","type":"mecatl_id_jag","logged_at":"2026-11-30T21:31:01Z","outcome":"success","component":"mecatl-broker","subjects":{"owner_id":"dex-dev","agent_actor_id":"actor-1"},"data":{"version":"1"}}
{"time":"2026-11-30T21:31:02Z","level":"INFO+2","msg":"audit_event","audit_id":"a3","type":"mecatl_tool_decision","logged_at":"2026-11-30T21:31:02Z","outcome":"denied","component":"mecatl-broker","subjects":{"owner_id":"dex-dev","agent_actor_id":"actor-1"},"data":{"version":"1","reason":"connection_required"}}
{"time":"2026-11-30T21:31:09Z","level":"INFO+2","msg":"audit_event","audit_id":"a4","type":"mecatl_tool_decision","logged_at":"2026-11-30T21:31:09Z","outcome":"success","component":"mecatl-broker","subjects":{"owner_id":"dex-dev","agent_actor_id":"actor-1"},"data":{"version":"1","gateway_token":{"iss":"https://as2","jti":"jti-42"}}}
{"time":"2026-11-30T21:31:10Z","level":"INFO+2","msg":"audit_event","audit_id":"a5","type":"mcp_tool_call","logged_at":"2026-11-30T21:31:10Z","outcome":"success","component":"vmcp-server","subjects":{"user_id":"dex-dev","gateway_token_jti":"jti-42"},"delegation":{"chain":[{"iss":"https://as1","sub":"https://as1/agent/actor-1"}],"truncated":false,"omitted":0,"malformed":false}}
{"time":"2026-11-30T21:31:11Z","level":"INFO+2","msg":"audit_event","audit_id":"a6","type":"mecatl_registration","logged_at":"2026-11-30T21:31:11Z","outcome":"success","component":"mecatl-broker","subjects":{}}
`,
}

func TestReport(t *testing.T) {
	var out bytes.Buffer
	report(&out, []byte(canned.issued), []byte(canned.calls), []byte(canned.log))
	got := out.String()
	for _, want := range []string{
		"dev                  …dev001",
		"echo                 …oth002",
		"Latest call's bearer: MATCH, issued to dev",
		"connection_required",
		"https://as1/agent/actor-1",
		"Gateway token: MATCH, the latest successful decision's jti jti-42 is the latest mcp_tool_call's",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}
	for _, leak := range []string{devToken, otherToken, "mecatl_registration"} {
		if strings.Contains(got, leak) {
			t.Errorf("report contains %q:\n%s", leak, got)
		}
	}
	if rows := strings.Count(got, "\n  11-30 21:31:"); rows != 5 {
		t.Errorf("report has %d audit rows, want 5:\n%s", rows, got)
	}
}

func TestReportMismatchAndMissing(t *testing.T) {
	calls := `[{"authorization":"Bearer someone-elses-token","tool":"echo"}]`
	log := strings.ReplaceAll(canned.log, `"gateway_token_jti":"jti-42"`, `"gateway_token_jti":"jti-43"`)
	var out bytes.Buffer
	report(&out, nil, []byte(calls), []byte(log))
	got := out.String()
	for _, want := range []string{
		"unavailable: not fetched",
		"Latest call's bearer: NO MATCH",
		"Gateway token: NO MATCH, latest successful decision jti-42, latest mcp_tool_call jti-43",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report lacks %q:\n%s", want, got)
		}
	}

	out.Reset()
	report(&out, []byte("[]"), []byte("[]"), []byte("not json\n"))
	if got := out.String(); !strings.Contains(got, "none (the log starts at the pod's last restart)") {
		t.Errorf("empty report:\n%s", got)
	}
}
