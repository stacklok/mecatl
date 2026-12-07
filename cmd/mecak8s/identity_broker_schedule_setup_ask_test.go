package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	mecatuiclient "github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/mcpbroker/mcpbrokertest/as2signin"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// scheduleSetupAskScript is a mock model that creates one schedule with the
// Schedule tool on each of four prompts. While its ask is pending, the first
// schedule runs twice, before and after setup, each run calling the calendar
// gateway tool; their reports fold into the paused conversation, so the
// conversation and the runs never take turns from the script at once.
const scheduleSetupAskScript = `{"turns":[
  {"tool_calls":[{"id":"call-nightly","name":"Schedule","args":{"verb":"create","name":"nightly","prompt":"summarize the open issues","cron":"0 0 1 1 *","mutating":true}}]},
  {"tool_calls":[{"id":"before-setup-call","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"after-setup-call","name":"mcp__calendar__echo","args":{"a":1}}]},
  {"text":"done"},
  {"text":"done"},
  {"tool_calls":[{"id":"call-weekly","name":"Schedule","args":{"verb":"create","name":"weekly","prompt":"list the stale branches","cron":"0 0 2 1 *"}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-monthly","name":"Schedule","args":{"verb":"create","name":"monthly","prompt":"close stale issues","cron":"0 0 3 1 *"}}]},
  {"text":"done"},
  {"tool_calls":[{"id":"call-yearly","name":"Schedule","args":{"verb":"create","name":"yearly","prompt":"archive old issues","cron":"0 0 4 1 *"}}]},
  {"text":"done"}
]}`

// streamedScheduleSetup is a schedule-setup ask's schedule as the streaming
// prompt sends it.
type streamedScheduleSetup struct {
	Name   string `json:"name"`
	Digest string `json:"digest"`
}

// streamedAsk is a permission ask as the streaming prompt sends it.
type streamedAsk struct {
	RunID         string
	AskID         string
	Tool          string
	ScheduleSetup *streamedScheduleSetup
}

// promptAnsweringAsks prompts the session over the streaming prompt endpoint
// with token and calls answer, which must resolve it, for each permission ask,
// until the run ends. It returns the asks and the tool results the prompt's
// stream carried, by call id.
func promptAnsweringAsks(t *testing.T, api, token, id, text string, answer func(streamedAsk)) ([]streamedAsk, map[session.ToolCallID]streamedToolResult) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, api+"/v1/sessions/"+id+"/prompt", strings.NewReader(`{"text":`+strconv.Quote(text)+`}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("prompt: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("prompt: status %d: %s", resp.StatusCode, raw)
	}
	var asks []streamedAsk
	results := map[session.ToolCallID]streamedToolResult{}
	scanner := bufio.NewScanner(resp.Body)
	// An event carries a tool call's arguments, up to a few MiB for a
	// gateway call at the MCP broker's cap.
	scanner.Buffer(make([]byte, 0, 64*1024), 16<<20)
	for scanner.Scan() {
		data, ok := strings.CutPrefix(scanner.Text(), "data: ")
		if !ok {
			continue
		}
		var ev struct {
			Type  string `json:"type"`
			RunID string `json:"run_id"`
			Ask   struct {
				AskID         string                 `json:"ask_id"`
				Tool          string                 `json:"tool"`
				ScheduleSetup *streamedScheduleSetup `json:"schedule_setup"`
			} `json:"ask"`
			ToolResult *streamedToolResult `json:"tool_result"`
		}
		if json.Unmarshal([]byte(data), &ev) != nil {
			continue
		}
		switch ev.Type {
		case string(session.EvToolResult):
			if ev.ToolResult != nil {
				results[ev.ToolResult.CallID] = *ev.ToolResult
			}
		case string(session.EvPermissionAsk):
			ask := streamedAsk{RunID: ev.RunID, AskID: ev.Ask.AskID, Tool: ev.Ask.Tool, ScheduleSetup: ev.Ask.ScheduleSetup}
			asks = append(asks, ask)
			answer(ask)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("read the prompt's events: %v", err)
	}
	return asks, results
}

// resolveAsk answers ask on session id as token.
func resolveAsk(t *testing.T, api, token, id string, ask streamedAsk, verdict string) {
	t.Helper()
	body, err := json.Marshal(map[string]string{"expected_run_id": ask.RunID, "ask_id": ask.AskID, "verdict": verdict})
	if err != nil {
		t.Fatal(err)
	}
	if status, resp := apiCall(t, http.MethodPost, api+"/v1/sessions/"+id+"/controls/resolve-ask", token, string(body)); status != http.StatusOK {
		t.Fatalf("resolve the ask: status %d: %s", status, resp)
	}
}

// TestAgentCreatedScheduleAsksItsOwnerToSetItUp runs the schedule-setup ask
// end to end through mecak8s with the identity broker, the real AS-1, AS-2,
// and vMCP, and the Redis schedule store. Alice's agent creates four
// schedules in her conversation. Each create asks her, in the conversation,
// to set the schedule up, naming the digest a read of the schedule shows.
//   - She approves the first: her client sets it up with her own fresh token
//     and the ask's digest, then answers. The agent's result says it is set
//     up, and the schedule is.
//   - She declines the second: it stays not_set_up and the result says so.
//   - The third changes while the ask is pending: setting it up with the
//     ask's digest is refused as stale, she declines, and it stays not set up.
//   - She answers allow on the fourth without setting it up: the answer alone
//     sets nothing up, and the result says so.
//
// While the first ask is pending, that schedule runs twice, each run a manual
// fire, which takes a timer's path. Before setup, a run opens without a grant:
// the model is offered no gateway tool and its call of one is an unknown tool.
// Once she sets it up from the ask, a run opens from the schedule's grant, is
// offered the calendar tool setup recorded, and calls it as Alice.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestAgentCreatedScheduleAsksItsOwnerToSetItUp(t *testing.T) {
	calendar := &connectedCalendar{backend: startCalendarBackend(t, true), provider: as2signin.NewTokenProvider(t, time.Hour)}
	mr := miniredis.RunT(t)
	model := &offeredTools{}
	g := serveConnectGatewayOn(t, scheduleSetupAskScript, calendar, gatewayHost{
		routes:                   map[string]*connectedCalendar{"tasks": newConnectedCalendar(t)},
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
		offered:                  model,
	})
	// Alice connects calendar, so setting a schedule up brings it in.
	status, page, _ := g.open(t, g.host.URL+"/v1/mcp/broker/connect", identityharness.Alice)
	wantRetryPage(t, status, page)
	lastFire := newFireLog(t, g.api+"/v1/schedules/nightly/fires", g.alice)
	// fireNightly runs nightly and returns its fire, and the calendar gateway
	// tools its run was offered.
	fireNightly := func() (scheduleFire, []string) {
		t.Helper()
		requests := model.count()
		if status, body := apiCall(t, http.MethodPost, g.api+"/v1/schedules/nightly/fire", g.alice, ""); status != http.StatusCreated {
			t.Fatalf("fire nightly: status %d: %s", status, body)
		}
		return lastFire(), model.calendarSince(requests)
	}
	source := &aliceSignIns{token: g.alice, fresh: func() string {
		return g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value()
	}}
	owner, err := mecatuiclient.NewClient(mecatuiclient.DialConfig{Server: g.grpc, TokenSource: source, IdentityBrokerSignIn: true})
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(func() { _ = owner.Close() })
	ctx := t.Context()
	id := g.createSession(t, g.alice)

	wantAsk := func(asks []streamedAsk, name string, results map[session.ToolCallID]streamedToolResult) {
		t.Helper()
		if len(asks) != 1 || asks[0].Tool != "Schedule" || asks[0].ScheduleSetup == nil || asks[0].ScheduleSetup.Name != name || asks[0].ScheduleSetup.Digest == "" {
			t.Fatalf("asks = %+v, want one schedule-setup ask for %s (results %+v)", asks, name, results)
		}
	}

	// Approve: set up with the ask's digest, then answer.
	asks, results := promptAnsweringAsks(t, g.api, g.alice, id, "schedule the nightly summary", func(ask streamedAsk) {
		if ask.ScheduleSetup == nil {
			t.Fatalf("ask %+v carries no schedule", ask)
		}
		if read := readScheduleSetup(t, g, ask.ScheduleSetup.Name); read.State != "not_set_up" || read.Digest != ask.ScheduleSetup.Digest {
			t.Errorf("the schedule while asked = %+v, want not_set_up at the ask's digest %q", read, ask.ScheduleSetup.Digest)
		}
		// Before setup, its run has no grant and no gateway tools.
		f, offered := fireNightly()
		if f.Authority != "no_grant" || f.Stop != "end_turn" || len(offered) != 0 {
			t.Errorf("a run before setup = %+v offered %v, want one without a grant or gateway tools", f, offered)
		} else if res := g.toolResult(t, session.SessionID(f.SessionID), "before-setup-call"); !res.IsError || !strings.Contains(res.Content, "unknown tool") {
			t.Errorf("a gateway call before setup = %+v, want an unknown tool", res)
		}
		g.wantCalendarRan(t, 0)
		if setup, _, err := owner.SetUpSchedule(ctx, ask.ScheduleSetup.Name, ask.ScheduleSetup.Digest); err != nil || !setup.IsSetUp() || len(setup.LeftOut) != 0 {
			t.Errorf("set up from the ask = %+v, %v; want set_up with calendar in", setup, err)
		}
		// Set up, its run opens from the grant, is offered the tool setup
		// recorded, and calls it as Alice.
		f, offered = fireNightly()
		if f.Authority != "schedule_grant" || f.Stop != "end_turn" || !slices.Equal(offered, []string{"mcp__calendar__echo"}) {
			t.Errorf("a run after setup = %+v offered %v, want one on the schedule's grant offered the tool setup recorded", f, offered)
		}
		g.wantCalendarRan(t, 1)
		g.wantCalendarResult(t, session.SessionID(f.SessionID), "after-setup-call")
		resolveAsk(t, g.api, g.alice, id, ask, session.VerdictStringAllowOnce)
	})
	wantAsk(asks, "nightly", results)
	if got := results["call-nightly"]; got.IsError || !strings.Contains(got.Content, "setup: set up; its owner approved it") {
		t.Fatalf("the agent's result = %+v, want set up", got)
	}
	if got := readScheduleSetup(t, g, "nightly"); got.State != "set_up" {
		t.Fatalf("nightly after approval = %+v, want set_up", got)
	}

	// Decline: the schedule stays not set up.
	asks, results = promptAnsweringAsks(t, g.api, g.alice, id, "schedule the weekly branch report", func(ask streamedAsk) {
		resolveAsk(t, g.api, g.alice, id, ask, session.VerdictStringDeny)
	})
	wantAsk(asks, "weekly", results)
	if got := results["call-weekly"]; got.IsError || !strings.Contains(got.Content, "setup: not set up; its owner declined") {
		t.Fatalf("the agent's result = %+v, want declined", got)
	}
	if got := readScheduleSetup(t, g, "weekly"); got.State != "not_set_up" {
		t.Fatalf("weekly after declining = %+v, want not_set_up", got)
	}

	// Changed while pending: setup with the ask's digest is refused.
	asks, results = promptAnsweringAsks(t, g.api, g.alice, id, "schedule the monthly cleanup", func(ask streamedAsk) {
		current, err := owner.GetSchedule(ctx, ask.ScheduleSetup.Name)
		if err != nil {
			t.Fatalf("GetSchedule: %v", err)
		}
		edited := current.Spec
		edited.Prompt = "close every issue"
		if _, err := owner.UpdateSchedule(ctx, edited); err != nil {
			t.Fatalf("UpdateSchedule: %v", err)
		}
		_, _, err = owner.SetUpSchedule(ctx, ask.ScheduleSetup.Name, ask.ScheduleSetup.Digest)
		if kind := mecatuiclient.ClassifyScheduleSetupError(err); err == nil || kind != mecatuiclient.ScheduleSetupStale {
			t.Errorf("setup at the ask's digest after an edit = %v (kind %v), want a stale refusal", err, kind)
		}
		resolveAsk(t, g.api, g.alice, id, ask, session.VerdictStringDeny)
	})
	wantAsk(asks, "monthly", results)
	if got := results["call-monthly"]; got.IsError || !strings.Contains(got.Content, "setup: not set up") {
		t.Fatalf("the agent's result = %+v, want not set up", got)
	}
	if got := readScheduleSetup(t, g, "monthly"); got.State == "set_up" {
		t.Fatalf("monthly after a refused setup = %+v, want not set up", got)
	}

	// Allow without setup: the answer only reports the owner's decision.
	asks, results = promptAnsweringAsks(t, g.api, g.alice, id, "schedule the yearly archive", func(ask streamedAsk) {
		resolveAsk(t, g.api, g.alice, id, ask, session.VerdictStringAllowOnce)
	})
	wantAsk(asks, "yearly", results)
	if got := results["call-yearly"]; got.IsError || !strings.Contains(got.Content, "setup: not set up; its owner's approval did not complete its setup") {
		t.Fatalf("the agent's result = %+v, want not set up", got)
	}
	if got := readScheduleSetup(t, g, "yearly"); got.State != "not_set_up" {
		t.Fatalf("yearly after an answer without setup = %+v, want not_set_up", got)
	}
}
