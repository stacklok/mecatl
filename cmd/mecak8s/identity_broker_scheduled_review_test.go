package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	mecatuiclient "github.com/stacklok/mecatl/cmd/mecatui/client"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/as1server/as1servertest"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/definitionloader"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// TestIdentityBrokerScheduledReviewRunsUnderItsOwnIdentities is #2817's
// scenario, through mecak8s's startup with the real AS-1, the embedded AS-2
// and vMCP, and the Redis schedule store. Calendar stands in for the
// reviewed service, with a read tool (echo) and a write tool (create_event).
//
//   - Alice creates a schedule that may make changes through the TUI's
//     client, connects calendar, and sets the schedule up there.
//   - The schedule fires with no one present (a manual fire, which takes a
//     timer's path): the run opens from the schedule's grant and its main
//     agent registers its own identity.
//   - The main agent starts a reviewer helper, a named definition whose tool
//     limit allows only calendar's read tool. The helper registers its own
//     identity under the main agent, is offered only the read tool, and
//     calls it; each agent's call reaches calendar as Alice, with an ID-JAG
//     issued to that agent.
//   - The broker refuses the helper a write by its tool limit, though the
//     schedule's own tool list allows it.
//   - From the helper's gateway event, and from the refused decision,
//     `mecak8s lineage` walks to the helper, the main agent, the scheduled
//     run's session, the schedule's grant record, and Alice.
//   - Alice's provider token never reaches the model, Mecatl's own state,
//     or the audit files; nor do her AS-1 tokens or the agents' credentials.
//
// It is not parallel: the protected routes' client secret is read from an
// environment variable.
func TestIdentityBrokerScheduledReviewRunsUnderItsOwnIdentities(t *testing.T) {
	const (
		reviewer     = "reviewer"
		helperPrompt = "read the calendar for the review"
	)
	agents := t.TempDir()
	definition := "---\nname: " + reviewer + "\ndescription: Reviews without changing anything.\nmcpServers: [calendar]\ntools: [Read, mcp__calendar__echo]\n---\nYou review.\n"
	if err := os.WriteFile(filepath.Join(agents, reviewer+".md"), []byte(definition), 0o600); err != nil {
		t.Fatal(err)
	}
	turns := []string{
		// The main agent reads, starts the reviewer, which reads and answers,
		// and ends.
		gatewayTurn("main-read"),
		`{"tool_calls":[{"id":"review","name":"Subagent","args":{"prompt":"` + helperPrompt + `","agent":"` + reviewer + `"}}]}`,
		gatewayTurn("reviewer-read"), scriptText,
		scriptText,
	}
	script := `{"turns":[` + strings.Join(append(turns, slices.Repeat([]string{`{"text":"must not run"}`}, 10)...), ",") + `]}`

	calendar := newConnectedCalendar(t)
	mcpsdk.AddTool(calendar.backend.server, &mcpsdk.Tool{Name: "create_event"}, func(context.Context, *mcpsdk.CallToolRequest, map[string]any) (*mcpsdk.CallToolResult, any, error) {
		t.Error("calendar ran a write")
		return &mcpsdk.CallToolResult{}, nil, nil
	})

	// The model pauses the run before the reviewer's answer, after its read,
	// so the test can reach the run's broker session while it is open. It
	// records the calendar tools each agent is offered.
	paused, resume := make(chan struct{}), make(chan struct{})
	release := sync.OnceFunc(func() { close(resume) })
	var offeredMu sync.Mutex
	offered := map[string][]string{}
	model := &offeredTools{before: func(ctx context.Context, req port.LLMRequest) {
		who := "main"
		if slices.ContainsFunc(req.Messages, func(m session.Message) bool {
			return m.Role == session.RoleUser && strings.Contains(m.Text, helperPrompt)
		}) {
			who = reviewer
		}
		offeredMu.Lock()
		for _, spec := range req.Tools {
			if strings.HasPrefix(spec.Name, "mcp__calendar__") && !slices.Contains(offered[who], spec.Name) {
				offered[who] = append(offered[who], spec.Name)
			}
		}
		offeredMu.Unlock()
		if !slices.ContainsFunc(req.Messages, func(m session.Message) bool { return m.ToolResult != nil && m.ToolResult.CallID == "reviewer-read" }) {
			return
		}
		close(paused)
		select {
		case <-resume:
		case <-ctx.Done():
		}
	}}
	mr := miniredis.RunT(t)
	g := serveConnectGatewayOn(t, script, calendar, gatewayHost{
		scheduleGrantMaxLifetime: scheduleGrantLifetime,
		args:                     []string{"--agents-dir", agents, "--redis-url", mr.Addr(), "--redis-allow-plaintext", "--redis-filesystem"},
		offered:                  model,
	})
	// Registered after the harness's cleanups, so it runs first: a failed
	// stage never leaves the run paused.
	t.Cleanup(release)
	schedules := g.api + "/v1/schedules"
	ctx := t.Context()

	stage := func(name string, f func(t *testing.T)) {
		t.Helper()
		if !t.Run(name, f) {
			t.FailNow()
		}
	}

	// State the stages share.
	var (
		tui       = &aliceSignIns{token: g.alice}
		idjags    int // ID-JAGs issued before the run
		fired     = make(chan scheduleFireResponse, 1)
		root      string
		child     string
		opened    identitybroker.Session
		mainAgent identitybroker.Registration
		helper    identitybroker.Registration
	)

	stage("set up the schedule", func(t *testing.T) {
		tui.fresh = func() string {
			return g.as1Server.SignIn(t, as1servertest.SignIn{User: identityharness.Alice}).Value()
		}
		client, err := mecatuiclient.NewClient(mecatuiclient.DialConfig{Server: g.grpc, TokenSource: tui, IdentityBrokerSignIn: true})
		if err != nil {
			t.Fatalf("NewClient: %v", err)
		}
		defer func() { _ = client.Close() }()
		created, err := client.CreateSchedule(t.Context(), mecatuiclient.ScheduleSpec{
			Name: "nightly", Prompt: "review the open issues", Trigger: mecatuiclient.ScheduleTrigger{Cron: "0 0 1 1 *"}, Mode: "yolo", Mutating: true,
		})
		if err != nil {
			t.Fatalf("CreateSchedule: %v", err)
		}
		if created.Setup == nil {
			t.Fatal("a new schedule has no setup status")
		}
		status, page, _ := g.open(t, g.host.URL+"/v1/mcp/broker/connect", identityharness.Alice)
		wantRetryPage(t, status, page)
		setup, _, err := client.SetUpSchedule(t.Context(), "nightly", created.Setup.Digest)
		if err != nil {
			t.Fatalf("SetUpSchedule: %v", err)
		}
		if !setup.IsSetUp() {
			t.Fatalf("setup = %+v, want set up", setup)
		}
		if len(setup.LeftOut) != 0 {
			t.Fatalf("setup left out %v, want calendar in", setup.LeftOut)
		}
		idjags = len(scheduledRunIDJAGs(t, g))
	})

	stage("fire with no one present", func(t *testing.T) {
		// The fire returns when the run ends, so it is posted off the
		// test's goroutine, under the test's context rather than the stage's.
		go func() { fired <- postFire(ctx, g.alice, schedules+"/nightly/fire") }()
		select {
		case <-paused:
		case r := <-fired:
			t.Fatalf("the fire returned %d before the reviewer answered: %s %v", r.status, r.body, r.err)
		case <-time.After(2 * time.Minute):
			t.Fatal("the run never reached the reviewer's answer")
		}
		sessions := g.diag.catalogueSessions()
		if len(sessions) != 1 {
			t.Fatalf("scheduled-run catalogues for sessions %v, want one for the run", sessions)
		}
		root = sessions[0]
		var found bool
		var err error
		opened, found, err = g.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: root})
		if err != nil {
			t.Fatalf("FindSession: %v", err)
		}
		if !found {
			t.Fatal("the run has no open broker session")
		}
		if opened.ScheduleID == "" {
			t.Fatal("the run's broker session names no schedule")
		}
		if !opened.HoldsRefreshToken {
			t.Fatal("the run's broker session holds no grant")
		}
		if opened.Owner.Subject != identityharness.Alice {
			t.Fatalf("the run's owner = %+v, want Alice", opened.Owner)
		}
		// Registering the main agent's instance again returns the agent it
		// registered as.
		mainAgent, err = g.built.IdentityBroker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
			SessionID: opened.ID, HostSessionID: root, Owner: opened.Owner, Incarnation: opened.Incarnation, Definition: builtinMainDefinition(),
		})
		if err != nil {
			t.Fatalf("register the run's main agent again: %v", err)
		}
	})

	stage("the reviewer helper reads", func(t *testing.T) {
		// The run's one registration with a parent is the reviewer's.
		registered := waitAuditRecord(t, g.auditFile, func(ev auditLine) bool {
			return ev.Type == identitybroker.TypeInstanceRegistered && ev.Outcome == "success" && ev.Data.Lineage.ParentRecord != ""
		})
		child = registered.Data.Lineage.HostSessionID
		if got := registered.Data.Lineage.Parent; got != mainAgent.Agent.Subject {
			t.Fatalf("the reviewer registered under %q, want the main agent %s", got, mainAgent.Agent.Subject)
		}
		records, _, err := definitionloader.Load(t.Context(), definitionloader.Config{Dirs: []string{agents}})
		if err != nil {
			t.Fatal(err)
		}
		var ref identitybroker.DefinitionRef
		for _, r := range records {
			if r.Ref.Source == identitybroker.SourceGlobal && r.Ref.Name == reviewer {
				ref = r.Ref
			}
		}
		// Registering the reviewer's instance again, under its definition
		// and the main agent, returns the agent it registered as, with a
		// fresh credential; another definition or parent would be refused.
		helper, err = g.built.IdentityBroker.RegisterAgent(t.Context(), identitybroker.RegisterAgentRequest{
			SessionID: opened.ID, HostSessionID: child, Owner: opened.Owner, Incarnation: registered.Subjects[identitybroker.SubjectAgentInstanceRef],
			Definition: ref, Parent: mainAgent.Agent, ParentHostSessionID: root,
		})
		if err != nil {
			t.Fatalf("register the reviewer again under the main agent: %v", err)
		}
		if got := registered.Subjects[identitybroker.SubjectAgentSPIFFEID]; helper.Agent.Subject != got {
			t.Fatalf("registering the reviewer again returned %s, want the agent it registered as, %s", helper.Agent.Subject, got)
		}
		if helper.Agent == mainAgent.Agent {
			t.Fatalf("the reviewer is the main agent %s, want its own identity", mainAgent.Agent.Subject)
		}

		offeredMu.Lock()
		mainTools, reviewerTools := slices.Sorted(slices.Values(offered["main"])), slices.Sorted(slices.Values(offered[reviewer]))
		offeredMu.Unlock()
		if want := []string{"mcp__calendar__create_event", "mcp__calendar__echo"}; !slices.Equal(mainTools, want) {
			t.Fatalf("the main agent was offered %v, want %v, the tools setup recorded", mainTools, want)
		}
		if want := []string{"mcp__calendar__echo"}; !slices.Equal(reviewerTools, want) {
			t.Fatalf("the reviewer was offered %v, want only %v", reviewerTools, want)
		}

		ops := g.diag.operations(root)
		if len(ops) != 2 {
			t.Fatalf("the run made %d gateway calls, want the main agent's and the reviewer's", len(ops))
		}
		for _, op := range ops {
			g.wantCompletedCall(t, op, g.diag.call(op))
		}
		g.wantCalendarRan(t, 2)

		// The run's listing, then each call: all for Alice, the listing and
		// the main agent's call as the main agent, the reviewer's as itself.
		issued := scheduledRunIDJAGs(t, g)[idjags:]
		if len(issued) != 3 {
			t.Fatalf("AS-1 issued %d ID-JAGs in the run, want the listing's, the main agent's, and the reviewer's", len(issued))
		}
		for i, claims := range issued {
			if claims["sub"] == nil {
				t.Fatalf("ID-JAG %d names no user", i+1)
			}
			if claims["sub"] != issued[0]["sub"] {
				t.Fatalf("ID-JAG %d is for %v, ID-JAG 1 for %v; want all for Alice", i+1, claims["sub"], issued[0]["sub"])
			}
		}
		for i, want := range []string{mainAgent.Agent.Subject, mainAgent.Agent.Subject, helper.Agent.Subject} {
			if got := issued[i]["act"].(map[string]any)["sub"]; got != want {
				t.Fatalf("ID-JAG %d acts as %v, want %s", i+1, got, want)
			}
		}
	})

	stage("the broker refuses a write", func(t *testing.T) {
		// The reviewer's own run and delegation, as its read's decision
		// names them.
		read := waitAuditRecord(t, g.auditFile, func(ev auditLine) bool {
			return ev.Type == identitybroker.TypeToolDecision && ev.Outcome == "success" && ev.Data.TranscriptPoint.ToolCallID == "reviewer-read"
		})
		// The harness never offers the reviewer the write tool, so the model
		// cannot call it; this is the broker's own defence-in-depth check,
		// called directly with the reviewer's identity while the run is open.
		args := sha256.Sum256([]byte("{}"))
		_, err := g.built.IdentityBroker.AuthorizeCall(t.Context(), identitybroker.AuthorizeCallRequest{
			SessionID: opened.ID, Credential: helper.Credential, OperationID: "op-refused-write", ToolCallID: "refused-write",
			RunID: read.Data.Lineage.Run, DelegationID: read.Data.Lineage.Delegation, RunOwner: opened.Owner,
			Method: identitybroker.MethodToolsCall, Server: "calendar", Tool: "calendar.create_event", ArgumentsSHA256: hex.EncodeToString(args[:]),
		})
		var refused *identitybroker.Error
		if !errors.As(err, &refused) {
			t.Fatalf("the reviewer's write = %v, want a broker refusal", err)
		}
		if refused.Code != identitybroker.CodePermissionDenied {
			t.Fatalf("the refusal's code = %s, want %s", refused.Code, identitybroker.CodePermissionDenied)
		}
		if refused.Reason != identitybroker.ReasonDenied {
			t.Fatalf("the refusal's reason = %s, want %s", refused.Reason, identitybroker.ReasonDenied)
		}
		if !strings.Contains(refused.Detail, "tool limit") {
			t.Fatalf("the refusal's detail = %q, want the agent's tool limit", refused.Detail)
		}
		if len(calendar.backend.calls()) != 2 {
			t.Fatalf("the calendar backend ran %d calls, want only the two reads", len(calendar.backend.calls()))
		}
	})

	stage("the run ends on the grant", func(t *testing.T) {
		release()
		select {
		case r := <-fired:
			if r.err != nil {
				t.Fatalf("fire: %v", r.err)
			}
			if r.status != http.StatusCreated {
				t.Fatalf("fire: status %d: %s", r.status, r.body)
			}
		case <-time.After(2 * time.Minute):
			t.Fatal("the run never ended")
		}
		f := newFireLog(t, schedules+"/nightly/fires", g.alice)()
		if f.SessionID != root {
			t.Fatalf("the fire ran session %s, want %s", f.SessionID, root)
		}
		if f.Authority != "schedule_grant" {
			t.Fatalf("the fire's authority = %q, want schedule_grant", f.Authority)
		}
		if f.Stop != "end_turn" {
			t.Fatalf("the fire stopped with %q (%s), want end_turn", f.Stop, f.Err)
		}
		_, open, err := g.built.IdentityBroker.FindSession(t.Context(), identitybroker.FindSessionRequest{RootHostSessionID: root})
		if err != nil {
			t.Fatalf("FindSession: %v", err)
		}
		if open {
			t.Fatal("after the run, its broker session is open")
		}
		// The reviewer's session is stored once it answers.
		g.wantCalendarResult(t, session.SessionID(root), "main-read")
		g.wantCalendarResult(t, session.SessionID(child), "reviewer-read")
	})

	// Alice's provider token reached the calendar backend, and never anything
	// the model saw or Mecatl's state.
	providerToken := calendar.provider.LastIssued()
	stage("no credential reaches the model or Mecatl's state", func(t *testing.T) {
		if providerToken == "" {
			t.Fatal("Alice's connect sign-in did not connect calendar")
		}
		for _, id := range []string{root, child} {
			conv, err := json.Marshal(g.conversation(t, session.SessionID(id)))
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(conv), providerToken) {
				t.Fatalf("session %s's conversation holds Alice's provider token", id)
			}
		}
		if key := redisKeyHolding(t, mr, providerToken, "mecatl:authserver:"); key != "" {
			t.Fatalf("Redis key %q holds Alice's provider token", key)
		}
		// The positive control: the embedded AS-2 keeps the token in its own
		// store, so the scan does find it there.
		if key := redisKeyHolding(t, mr, providerToken, ""); !strings.HasPrefix(key, "mecatl:authserver:") {
			t.Fatalf("Redis key holding Alice's provider token = %q, want one in the embedded AS-2's store", key)
		}
	})

	g.built.Close() // sends the records still queued
	files := []string{g.auditFile, gatewayAuditFile(g.auditFile)}

	stage("the trail reaches the user", func(t *testing.T) {
		var events []auditLine
		for _, file := range files {
			events = append(events, readAuditFile(t, file)...)
		}
		var grant, refusal string
		for _, ev := range events {
			switch {
			case ev.Type == identitybroker.TypeScheduleSetup && ev.Outcome == "success":
				grant = ev.AuditID
			case ev.Type == identitybroker.TypeToolDecision && ev.Data.TranscriptPoint.ToolCallID == "refused-write":
				if refusal != "" {
					t.Fatalf("two decisions of the refused write: %s and %s", refusal, ev.AuditID)
				}
				refusal = ev.AuditID
				if ev.Outcome == "success" {
					t.Fatalf("the write's decision %s succeeded, want a refusal", ev.AuditID)
				}
				if got := ev.Subjects[identitybroker.SubjectAgentSPIFFEID]; got != helper.Agent.Subject {
					t.Fatalf("the refused decision names agent %q, want the reviewer %s", got, helper.Agent.Subject)
				}
				if want := "calendar only echo,sign_in"; ev.Data.Ceiling != want {
					t.Fatalf("the refused decision's ceiling = %q, want the reviewer's %q", ev.Data.Ceiling, want)
				}
				if ev.Data.Schedule == nil {
					t.Fatalf("the refused decision %s carries no schedule mark", ev.AuditID)
				}
			}
		}
		if grant == "" {
			t.Fatal("no setup record")
		}
		if refusal == "" {
			t.Fatal("no decision record of the refused write")
		}

		// wantTrail fails t unless trail runs from the reviewer through the
		// main agent to the run's session, its grant record, and Alice.
		wantTrail := func(from string, trail lineage.Trail) {
			t.Helper()
			c := trail.Creation
			if c == nil || len(c.Links) != 2 {
				t.Fatalf("trail from %s has creation ancestry %+v, want the reviewer and the main agent", from, c)
			}
			if c.Links[0].Agent != helper.Agent.Subject {
				t.Fatalf("trail from %s starts at agent %s, want the reviewer %s", from, c.Links[0].Agent, helper.Agent.Subject)
			}
			if !strings.Contains(c.Links[0].Definition, reviewer) {
				t.Fatalf("trail from %s names the acting definition %q, want the reviewer's", from, c.Links[0].Definition)
			}
			if c.Links[1].Agent != mainAgent.Agent.Subject {
				t.Fatalf("trail from %s names parent %s, want the main agent %s", from, c.Links[1].Agent, mainAgent.Agent.Subject)
			}
			if c.End != lineage.EndRoot {
				t.Fatalf("trail from %s's creation ancestry ends %q, want at the root", from, c.End)
			}
			d := trail.Delegation
			if d == nil || len(d.Links) != 1 {
				t.Fatalf("trail from %s has delegation chain %+v, want the main agent's one delegation", from, d)
			}
			if d.Links[0].DelegatingAgent != mainAgent.Agent.Subject {
				t.Fatalf("trail from %s's delegation is from %s, want the main agent %s", from, d.Links[0].DelegatingAgent, mainAgent.Agent.Subject)
			}
			s := trail.Session
			if s == nil {
				t.Fatalf("trail from %s reaches no session", from)
			}
			if s.SessionID != opened.ID {
				t.Fatalf("trail from %s reaches session %s, want the run's %s", from, s.SessionID, opened.ID)
			}
			if s.Schedule == nil {
				t.Fatalf("trail from %s's session carries no schedule mark", from)
			}
			if s.Schedule.ID != opened.ScheduleID {
				t.Fatalf("trail from %s's session is of schedule %q, want %q", from, s.Schedule.ID, opened.ScheduleID)
			}
			if s.Schedule.Setup {
				t.Fatalf("trail from %s's session is a setup's listing, want a run", from)
			}
			if s.Schedule.GrantRecord != grant {
				t.Fatalf("trail from %s's run was opened from grant record %q, want the setup's %s", from, s.Schedule.GrantRecord, grant)
			}
			if s.UserRecord != grant {
				t.Fatalf("trail from %s names user record %q, want the setup's %s", from, s.UserRecord, grant)
			}
			if s.Owner == nil {
				t.Fatalf("trail from %s names no owner", from)
			}
			if s.Owner.ID != identityharness.Alice {
				t.Fatalf("trail from %s's owner = %q, want %q", from, s.Owner.ID, identityharness.Alice)
			}
			if s.Owner.Issuer != g.h.IdP.Issuer() {
				t.Fatalf("trail from %s's owner issuer = %q, want the company IdP %q", from, s.Owner.Issuer, g.h.IdP.Issuer())
			}
			if s.Owner.Provenance != identitybroker.ProvenanceVerified {
				t.Fatalf("trail from %s's owner provenance = %q, want verified", from, s.Owner.Provenance)
			}
			if s.User == nil {
				t.Fatalf("trail from %s names no user", from)
			}
			if s.User.Issuer != g.as1Server.Issuer() {
				t.Fatalf("trail from %s's user issuer = %q, want AS-1 %q", from, s.User.Issuer, g.as1Server.Issuer())
			}
			if s.User.Provenance != identitybroker.ProvenanceVerified {
				t.Fatalf("trail from %s's user provenance = %q, want verified", from, s.User.Provenance)
			}
		}

		var helperEvents []string
		for _, ev := range events {
			if ev.Component != "vmcp-server" || ev.Type != "mcp_tool_call" {
				continue
			}
			if trail := traceLineage(t, files, "--record", ev.AuditID); len(trail.Creation.Links) == 2 {
				helperEvents = append(helperEvents, ev.AuditID)
			}
		}
		if len(helperEvents) != 1 {
			t.Fatalf("gateway events %v trace to the reviewer, want one", helperEvents)
		}
		trail := traceLineage(t, files, "--record", helperEvents[0])
		if !trail.Complete {
			t.Fatalf("trail from the reviewer's gateway event = %+v, want a complete one", trail)
		}
		wantTrail("the reviewer's gateway event", trail)

		// The refused decision traces the same way, marked as refused.
		refused := traceLineage(t, files, "--record", refusal)
		if refused.StartOutcome == "" {
			t.Fatal("trail from the refused decision has no start outcome, want its refusal")
		}
		if refused.Complete {
			t.Fatal("trail from the refused decision is complete, want it marked as never accepted")
		}
		wantTrail("the refused decision", refused)
	})

	stage("no credential reaches the audit files", func(t *testing.T) {
		var raw []byte
		for _, file := range files {
			b, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			raw = append(raw, b...)
		}
		credentials := []string{g.alice, tui.token, providerToken, mainAgent.Credential.Value(), helper.Credential.Value()}
		for _, r := range g.as1.Requests() {
			credentials = append(credentials, r.ClientAssertion, r.Assertion, r.ActorToken, r.IssuedToken)
		}
		for i, c := range credentials {
			if c != "" && strings.Contains(string(raw), c) {
				t.Fatalf("an audit event carries credential %d", i)
			}
		}
		// Tokens never seen here, such as AS-2's gateway tokens, are looked
		// for by shape. Positive control: Alice's access token, a JWT, has
		// that shape.
		if !credentialShape.MatchString(g.alice) {
			t.Fatal("the token-shape scan misses a JWT")
		}
		if m := credentialShape.FindString(string(raw)); m != "" {
			t.Fatalf("an audit event carries a token-shaped value starting %.12q", m)
		}
	})
}

// scheduleFireResponse is the response to a fire posted off the test's
// goroutine.
type scheduleFireResponse struct {
	status int
	body   string
	err    error
}

// postFire posts a fire to url as token's caller, without failing a test, so
// it can run while the test drives the paused run.
func postFire(ctx context.Context, token, url string) scheduleFireResponse {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, nil)
	if err != nil {
		return scheduleFireResponse{err: err}
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return scheduleFireResponse{err: err}
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	return scheduleFireResponse{status: resp.StatusCode, body: string(body), err: err}
}

// waitAuditRecord returns the first record in the audit file at path that
// match accepts, waiting for queued records.
func waitAuditRecord(t *testing.T, path string, match func(auditLine) bool) auditLine {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			events := readAuditFile(t, path)
			if i := slices.IndexFunc(events, match); i >= 0 {
				return events[i]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no matching record in %s", path)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
