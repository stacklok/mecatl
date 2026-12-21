package modelexec_test

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

func TestProgressSummary(t *testing.T) {
	next := time.Date(2026, 12, 20, 1, 2, 3, 4, time.FixedZone("x", 3600))
	one := new(int64(1))
	for name, tc := range map[string]struct {
		p    modelexec.Progress
		want string
	}{
		"zero": {modelexec.Progress{}, "progress(unset)"},
		"multi branch": {modelexec.Progress{ContentDelta: &modelexec.ContentDelta{}, Status: &modelexec.InvocationStatus{}},
			"progress(invalid branches=2)"},
		"content": {modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: 2, PartIndex: 1, Kind: session.ResponseContentReasoning, Text: "héllo"}},
			"content-delta item=2 part=1 kind=reasoning bytes=6"},
		"content empty": {modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput}},
			"content-delta item=0 part=0 kind=output bytes=0"},
		"content bad kind": {modelexec.Progress{ContentDelta: &modelexec.ContentDelta{Kind: "a\nb"}},
			`content-delta item=0 part=0 kind="a\nb" bytes=0`},
		"call": {modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ItemIndex: 3, ProviderCallID: "call_1", Name: "read", Arguments: []byte(`{"a":1}`)}},
			`call-delta item=3 provider-call-id="call_1" name="read" arg-bytes=7`},
		"call args only": {modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{Arguments: []byte("xyz")}},
			"call-delta item=0 arg-bytes=3"},
		"call newline name": {modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{ProviderCallID: "a\r\nb", Name: "n\u2028m"}},
			`call-delta item=0 provider-call-id="a\r\nb" name="n\u2028m" arg-bytes=0`},
		"call long name": {modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{Name: strings.Repeat("é", 100)}},
			`call-delta item=0 name="` + strings.Repeat("é", 32) + `"... arg-bytes=0`},
		// Byte 64 lands inside a 2-byte rune, so the cut backs off to byte 63.
		"call mid-rune name": {modelexec.Progress{CallDelta: &modelexec.RequestedCallDelta{Name: "a" + strings.Repeat("é", 40)}},
			`call-delta item=0 name="a` + strings.Repeat("é", 31) + `"... arg-bytes=0`},
		"usage": {modelexec.Progress{UsageSnapshot: &session.UsageReport{State: session.UsageReportActive, Buckets: []session.UsageBucket{{SelectedModel: new("m"), Counters: session.UsageCounters{Input: one}}}}},
			`usage-snapshot state=active buckets=1 [model="m" in=1]`},
		"cleared": {modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}},
			"status phase=cleared"},
		"upstream": {modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingUpstream}},
			"status phase=waiting-upstream"},
		"retry": {modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusWaitingRetry, Attempt: 2, MaxAttempts: 5,
			NextAttemptAt: next, FailureClass: session.InvocationFailureRateLimit, HTTPStatus: 429, TransportKind: modelexec.TransportFailureTLS}},
			"status phase=waiting-retry attempt=2 max-attempts=5 class=rate-limit http=429 transport=tls next=2026-12-20T00:02:03.000000004Z"},
		"unset phase": {modelexec.Progress{Status: &modelexec.InvocationStatus{FailureClass: "bad\nclass"}},
			`status phase=InvocationStatusPhase(0) class="bad\nclass"`},
	} {
		t.Run(name, func(t *testing.T) {
			got := tc.p.Summary()
			if got != tc.want {
				t.Fatalf("Summary = %q; want %q", got, tc.want)
			}
			if !utf8.ValidString(got) {
				t.Fatalf("summary is not valid UTF-8: %q", got)
			}
			if strings.ContainsAny(got, "\n\r\u2028\u2029") {
				t.Fatalf("summary spans lines: %q", got)
			}
		})
	}
}

func TestProgressSummaryOmitsPayload(t *testing.T) {
	sentinels := []string{
		"SECRET_DELTA_TEXT_SENTINEL", "SECRET_REASONING_SENTINEL", "SECRET_REFUSAL_SENTINEL", "SECRET_DELTA_ARGS_SENTINEL",
		"SECRET_STATUS_SUMMARY_SENTINEL",
	}
	for name, p := range map[string]modelexec.Progress{
		"output":         {ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentOutput, Text: sentinels[0]}},
		"reasoning":      {ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentReasoning, Text: sentinels[1]}},
		"refusal":        {ContentDelta: &modelexec.ContentDelta{Kind: session.ResponseContentRefusal, Text: sentinels[2]}},
		"call":           {CallDelta: &modelexec.RequestedCallDelta{ProviderCallID: "id", Name: "tool", Arguments: []byte(`{"a":"` + sentinels[3] + `"}`)}},
		"status":         {Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusRetrying, Attempt: 1, Summary: sentinels[4]}},
		"cleared status": {Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared, Summary: sentinels[4]}},
	} {
		t.Run(name, func(t *testing.T) {
			got := p.Summary()
			for _, s := range sentinels {
				if strings.Contains(got, s) {
					t.Errorf("summary leaks %s: %q", s, got)
				}
			}
			if strings.ContainsAny(got, "\n\r") {
				t.Errorf("summary spans lines: %q", got)
			}
		})
	}
}

func TestProgressIsNotStringer(t *testing.T) {
	var p any = modelexec.Progress{}
	if _, ok := p.(fmt.Stringer); ok {
		t.Fatal("Progress implements fmt.Stringer; delta payloads must not render implicitly")
	}
}
