package ui

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

// launchControl is a fake enrollment server: connect answers come from fn.
type launchControl struct {
	mu       sync.Mutex
	connects int
	cancels  int
	retries  int
	fn       func(call int) (client.WorkspaceEnrollment, error)
	retryFn  func() client.WorkspaceEnrollment
}

func (c *launchControl) ConnectWorkspaceServices(context.Context, string) (client.WorkspaceEnrollment, error) {
	c.mu.Lock()
	c.connects++
	n := c.connects
	c.mu.Unlock()
	return c.fn(n)
}

func (c *launchControl) RetryWorkspaceEnrollment(_ context.Context, _ string, id string) (client.WorkspaceEnrollment, error) {
	c.mu.Lock()
	c.retries++
	c.mu.Unlock()
	if c.retryFn != nil {
		return c.retryFn(), nil
	}
	return client.WorkspaceEnrollment{ID: id, Status: client.WorkspaceEnrollmentFailed}, nil
}

func (c *launchControl) CancelWorkspaceEnrollment(_ context.Context, _ string, id string) (client.WorkspaceEnrollment, error) {
	c.mu.Lock()
	c.cancels++
	c.mu.Unlock()
	return client.WorkspaceEnrollment{ID: id, Status: client.WorkspaceEnrollmentCancelled}, nil
}

func (c *launchControl) connectCalls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.connects
}

// launchMCP is a connector-status reader; inventory and err are what the
// launch-time read returns.
type launchMCP struct {
	*fakeMCP
	mu        sync.Mutex
	inventory client.MCPConnectorInventory
	err       error
	reads     int
}

func (f *launchMCP) ListMCPConnectors(context.Context, string) (client.MCPConnectorInventory, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.reads++
	return f.inventory, f.err
}

func inventoryWith(availability, state string) client.MCPConnectorInventory {
	return client.MCPConnectorInventory{Availability: availability, EnrollmentState: state}
}

var pendingWithLink = func(id string) client.WorkspaceEnrollment {
	return client.WorkspaceEnrollment{ID: id, Status: client.WorkspaceEnrollmentPending, PresentationURL: "https://consent.example/" + id}
}

// launchEnv wires a model with fakes. No browser, no network.
type launchEnv struct {
	t       *testing.T
	control *launchControl
	mcp     *launchMCP // nil when the status read is not wired
	send    *fakeSender
	mu      sync.Mutex
	opened  []string
	openErr error // returned by OpenURL when set
	caps    client.Capabilities
}

func (e *launchEnv) openedURLs() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.opened...)
}

func newLaunchEnv(t *testing.T, statusRead bool, connect func(int) (client.WorkspaceEnrollment, error)) *launchEnv {
	t.Helper()
	e := &launchEnv{t: t, control: &launchControl{fn: connect}, send: &fakeSender{}}
	e.caps = client.Capabilities{WorkspaceEnrollment: true, MCPConnectorStatus: statusRead}
	if statusRead {
		e.mcp = &launchMCP{fakeMCP: &fakeMCP{}, inventory: inventoryWith("available", "not_started")}
	}
	return e
}

func (e *launchEnv) model(initialPrompt string, noDisplay bool) Model {
	e.t.Helper()
	conv := &fakeConv{recv: &fakeRecver{gate: make(chan struct{})}, send: e.send, caps: e.caps}
	deps := Deps{
		Session: conv, Conv: conv, Theme: aztec(), Server: "127.0.0.1:8080", Workspace: "/workspace",
		Mode: "default", Model: "mock-model", Ctx: e.t.Context(), NoAltScreen: true,
		WorkspaceEnrollment: e.control, InitialPrompt: initialPrompt, NoBrowserDisplay: noDisplay,
		OpenURL: func(_ context.Context, u string) error {
			e.mu.Lock()
			e.opened = append(e.opened, u)
			e.mu.Unlock()
			return e.openErr
		},
	}
	if e.mcp != nil {
		deps.MCP = e.mcp
	}
	m := newTestModelFromDeps(deps)
	mm, _ := m.Update(tea.WindowSizeMsg{Width: 100, Height: 30})
	return mm.(Model)
}

// runCmdBounded runs cmd, dropping commands that block (timers, readers).
func runCmdBounded(cmd tea.Cmd) tea.Msg {
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	select {
	case msg := <-done:
		return msg
	case <-time.After(60 * time.Millisecond):
		return nil
	}
}

// pump feeds commands' messages back through Update until none are left.
func pump(m Model, cmds ...tea.Cmd) Model {
	for steps := 0; len(cmds) > 0 && steps < 300; steps++ {
		c := cmds[0]
		cmds = cmds[1:]
		if c == nil {
			continue
		}
		msg := runCmdBounded(c)
		if msg == nil {
			continue
		}
		if batch, ok := msg.(tea.BatchMsg); ok {
			cmds = append(cmds, batch...)
			continue
		}
		mm, next := m.Update(msg)
		m = mm.(Model)
		cmds = append(cmds, next)
	}
	return m
}

// bindNew is what /clear, /models, /effort and a worktree switch do: reset the
// session-derived state, then bind the successor through applySessionReady.
func (e *launchEnv) bindNew(m Model, id string) Model {
	e.t.Helper()
	m = m.resetSession()
	mm, cmd, _ := m.applySessionReady(client.SessionReadyMsg{SessionID: id, Capabilities: e.caps})
	return pump(mm.(Model), cmd)
}

func (e *launchEnv) initialBind(m Model, id string) Model {
	e.t.Helper()
	mm, cmd := m.Update(client.SessionReadyMsg{SessionID: id, Capabilities: e.caps})
	return pump(mm.(Model), cmd)
}

// resume is finishStartupResume on an adopted session.
func (e *launchEnv) resume(m Model, id string) Model {
	e.t.Helper()
	m.sessionID = id
	m.caps = e.caps
	m.startupAdopted = true
	m.phase = phaseIdle
	mm, cmd := m.finishStartupResume()
	return pump(mm.(Model), cmd)
}

func connected(id string) (client.WorkspaceEnrollment, error) {
	return client.WorkspaceEnrollment{ID: id, Status: client.WorkspaceEnrollmentConnected}, nil
}

func TestLaunchNewSessionConnects(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	m := e.initialBind(e.model("", false), "s1")
	if e.control.connectCalls() != 1 {
		t.Fatalf("connect calls = %d, want 1 for a new session", e.control.connectCalls())
	}
	if got := e.openedURLs(); len(got) != 0 {
		t.Fatalf("opened %v for an already-connected enrollment", got)
	}
	if m.workspaceEnrollmentNotice != "" || m.enrollment.auto {
		t.Fatalf("notice %q, auto %t after connecting", m.workspaceEnrollmentNotice, m.enrollment.auto)
	}
}

// TestLaunchDecision pins when a bound session starts a connect: always for a
// new session, and on resume only when the server reports the services are not
// connected (reconnecting a connected session withdraws its tools).
func TestLaunchDecision(t *testing.T) {
	for _, tc := range []struct {
		name        string
		status      bool // the connector-status read is available
		resume      bool
		inv         client.MCPConnectorInventory
		readErr     error
		wantConnect int
		wantHint    bool // a /mcp-refresh hint is shown instead
	}{
		{name: "new session", status: true, inv: inventoryWith("available", "not_started"), wantConnect: 1},
		{name: "new session, status read refused", status: true, readErr: errors.New("failed precondition"), wantConnect: 1},
		{name: "resume completed", status: true, resume: true, inv: inventoryWith("available", "completed")},
		{name: "resume not required", status: true, resume: true, inv: inventoryWith("available", "not_required")},
		{name: "resume not started", status: true, resume: true, inv: inventoryWith("available", "not_started"), wantConnect: 1},
		{name: "resume unknown", status: true, resume: true, inv: inventoryWith("available", "unknown"), wantConnect: 1},
		{name: "resume unavailable", status: true, resume: true, inv: inventoryWith("unavailable", "unknown"), wantConnect: 1},
		{name: "resume, status read refused", status: true, resume: true, readErr: errors.New("failed precondition"), wantHint: true},
		{name: "resume, no status capability", resume: true, wantHint: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLaunchEnv(t, tc.status, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
			if tc.status {
				e.mcp.inventory, e.mcp.err = tc.inv, tc.readErr
			}
			m := e.model("", false)
			if tc.resume {
				m = e.resume(m, "s1")
			} else {
				m = e.initialBind(m, "s1")
			}
			if got := e.control.connectCalls(); got != tc.wantConnect {
				t.Fatalf("connect calls = %d, want %d", got, tc.wantConnect)
			}
			if got := len(e.openedURLs()); got != tc.wantConnect {
				t.Fatalf("opened %v, want %d", e.openedURLs(), tc.wantConnect)
			}
			if m.enrollment.auto != (tc.wantConnect == 1) {
				t.Fatalf("auto = %t, enrollment %+v", m.enrollment.auto, m.enrollment)
			}
			if hint := strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh"); hint != tc.wantHint {
				t.Fatalf("notice = %q, want hint %t", m.workspaceEnrollmentNotice, tc.wantHint)
			}
		})
	}
}

func TestLaunchPendingEnrollmentIsPolledWithoutASecondBrowser(t *testing.T) {
	e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	e.mcp.inventory = inventoryWith("unavailable", "unknown")
	m := e.initialBind(e.model("", false), "s1")
	if got := e.openedURLs(); len(got) != 1 {
		t.Fatalf("first bind opened %v", got)
	}
	// The same enrollment is presented again to a later bind (here the status
	// read reports it pending): it is observed and polled, not opened again.
	e.mcp.inventory = inventoryWith("available", "pending")
	m = e.bindNew(m, "s2")
	if got := e.openedURLs(); len(got) != 1 {
		t.Fatalf("a pending enrollment already presented opened the browser again: %v", got)
	}
	if !m.enrollment.presentationDelivered || m.enrollment.Status != client.WorkspaceEnrollmentPending {
		t.Fatalf("enrollment = %+v, want a polled pending enrollment", m.enrollment)
	}
	before := e.control.connectCalls()
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	if e.control.connectCalls() != before+1 {
		t.Fatalf("poll did not call connect: %d -> %d", before, e.control.connectCalls())
	}
	if got := e.openedURLs(); len(got) != 1 {
		t.Fatalf("poll opened the browser: %v", got)
	}
}

func TestLaunchBurstOpensOncePerEnrollment(t *testing.T) {
	// The same enrollment ID answered to every bind opens exactly once.
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("only"), nil })
	m := e.initialBind(e.model("", false), "s1")
	for _, id := range []string{"s2", "s3", "s4"} {
		m = e.bindNew(m, id)
	}
	if got := e.openedURLs(); len(got) != 1 {
		t.Fatalf("OpenURL calls = %d (%v), want 1 for one enrollment ID", len(got), got)
	}
}

func TestLaunchCancelThenRebindDoesNotConnectUntilRefresh(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("", false), "s1")
	mm, cmd := m.runToolsCancel()
	m = pump(mm.(Model), cmd)
	if e.control.cancels != 1 || !m.launch.isDeclined() {
		t.Fatalf("cancels = %d, declined = %t", e.control.cancels, m.launch.isDeclined())
	}
	calls := e.control.connectCalls()

	m = e.bindNew(m, "s2")
	m = e.bindNew(m, "s3")
	if e.control.connectCalls() != calls {
		t.Fatalf("connect calls went %d -> %d after a cancel; no automatic start allowed", calls, e.control.connectCalls())
	}
	if !strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh") {
		t.Fatalf("notice = %q, want the /mcp-refresh hint", m.workspaceEnrollmentNotice)
	}

	// An explicit /mcp-refresh always works and clears the latch.
	mm, cmd = m.runMCPRefresh()
	m = pump(mm.(Model), cmd)
	if e.control.connectCalls() != calls+1 || m.launch.isDeclined() {
		t.Fatalf("/mcp-refresh: connect calls %d (want %d), declined %t", e.control.connectCalls(), calls+1, m.launch.isDeclined())
	}
	m = e.bindNew(m, "s4")
	if e.control.connectCalls() != calls+2 {
		t.Fatalf("after /mcp-refresh a new bind must start again: %d", e.control.connectCalls())
	}
}

func TestLaunchDeniedAndExpiredSetTheDeclinedLatch(t *testing.T) {
	for _, status := range []client.WorkspaceEnrollmentStatus{client.WorkspaceEnrollmentDenied, client.WorkspaceEnrollmentExpired} {
		t.Run(string(status), func(t *testing.T) {
			e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) {
				return client.WorkspaceEnrollment{ID: "b1", Status: status}, nil
			})
			m := e.initialBind(e.model("", false), "s1")
			calls := e.control.connectCalls()
			e.bindNew(m, "s2")
			if !m.launch.isDeclined() || e.control.connectCalls() != calls {
				t.Fatalf("declined %t, connect calls %d -> %d", m.launch.isDeclined(), calls, e.control.connectCalls())
			}
		})
	}
}

func TestLaunchNoDisplayShowsTheLinkAndOpensNothing(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("", true), "s1")
	const link = "https://consent.example/b1"
	if got := e.openedURLs(); len(got) != 0 {
		t.Fatalf("opened %v without a display", got)
	}
	if !strings.Contains(m.workspaceEnrollmentNotice, link) || !strings.Contains(m.workspaceEnrollmentNotice, "ctrl+y") {
		t.Fatalf("notice = %q, want the link and its copy key", m.workspaceEnrollmentNotice)
	}
	for _, block := range m.conv.testBlocks() {
		if strings.Contains(testCardText(block), link) {
			t.Fatal("the link was written to the conversation")
		}
	}
	if !m.enrollment.presentationDelivered {
		t.Fatalf("enrollment = %+v, want it observed", m.enrollment)
	}
	// The copy key copies the link; nothing is copied before it is pressed.
	mm, cmd, handled := m.promptKey(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl})
	if !handled || cmd == nil || !strings.Contains(stripANSIstr(mm.(Model).idleFooterLeft()), "link copied") {
		t.Fatalf("copy key: handled %t, cmd %v, footer %q", handled, cmd != nil, stripANSIstr(mm.(Model).idleFooterLeft()))
	}
	// A poll keeps the link visible, and connecting drops it.
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	if !strings.Contains(m.workspaceEnrollmentNotice, link) {
		t.Fatalf("poll dropped the link from the notice: %q", m.workspaceEnrollmentNotice)
	}
	m.enrollment = workspaceEnrollmentState{}
	if _, cmd := m.copyEnrollmentLink(); cmd != nil {
		t.Fatal("a cleared enrollment still copies a link")
	}
}

func TestLaunchPendingWithTheDeclinedLatchIsObservedNotOpened(t *testing.T) {
	e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("old"), nil })
	e.mcp.inventory = inventoryWith("available", "pending")
	m := e.model("", false)
	m.launch.setDeclined(true)
	m = e.resume(m, "s1")
	if e.control.connectCalls() != 1 {
		t.Fatalf("connect calls = %d, want one observing call", e.control.connectCalls())
	}
	if got := e.openedURLs(); len(got) != 0 {
		t.Fatalf("the browser opened for a pending enrollment after a cancel: %v", got)
	}
	if !m.enrollment.presentationDelivered || !strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh") {
		t.Fatalf("enrollment %+v, notice %q; want it polled with the /mcp-refresh hint", m.enrollment, m.workspaceEnrollmentNotice)
	}
	if m.enrollment.auto {
		t.Fatal("typed prompts would be held for an enrollment the user declined")
	}

	// The hint is true: /mcp-refresh clears the latch and presents the link.
	mm, cmd := m.runMCPRefresh()
	m = pump(mm.(Model), cmd)
	if got := e.openedURLs(); len(got) != 1 || got[0] != "https://consent.example/old" {
		t.Fatalf("/mcp-refresh opened %v, want the pending enrollment's link once", got)
	}
	if e.control.connectCalls() != 2 || e.control.cancels != 0 {
		t.Fatalf("connect calls %d, cancels %d; want a second connect and no cancel", e.control.connectCalls(), e.control.cancels)
	}
	if m.launch.isDeclined() || !m.enrollment.presentationDelivered {
		t.Fatalf("latch %t, enrollment %+v", m.launch.isDeclined(), m.enrollment)
	}
}

func TestLaunchAlreadyOpenedEnrollmentIsReopenedByAnExplicitRefresh(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("", false), "s1")
	m = e.bindNew(m, "s2") // same ID again: observed, not opened
	if got := e.openedURLs(); len(got) != 1 {
		t.Fatalf("opened %v", got)
	}
	mm, cmd := m.runMCPRefresh()
	_ = pump(mm.(Model), cmd)
	if got := e.openedURLs(); len(got) != 2 {
		t.Fatalf("explicit refresh opened %v, want the link presented again", got)
	}
}

func TestLaunchTimeoutDropsTheLinkAndSeedKeepsATypedDraft(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("seed prompt", true), "s1")
	if m.enrollment.link == "" {
		t.Fatal("no link to drop")
	}
	m = typeText(t, m, "my own draft")
	m.enrollment.busy = true
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: checkAction, sessionID: m.sessionID, targetEnrollmentID: "b1", gen: m.enrollment.controlGen, err: context.DeadlineExceeded,
	})
	m = pump(mm.(Model), cmd)
	if got := m.enrollment.link; got != "" {
		t.Fatalf("link survived a timeout: %q", got)
	}
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "seed prompt" {
		t.Fatalf("sent %v, want the seed released once", got)
	}
	if got := m.prompt.Value(); got != "my own draft" {
		t.Fatalf("draft = %q, want the typed draft kept", got)
	}
}

func TestLaunchSeedDoesNotOverwriteATypedDraft(t *testing.T) {
	e := newLaunchEnv(t, false, func(n int) (client.WorkspaceEnrollment, error) {
		if n == 1 {
			return pendingWithLink("b1"), nil
		}
		return connected("b1")
	})
	m := e.initialBind(e.model("seed prompt", false), "s1")
	m = typeText(t, m, "my own draft")
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "seed prompt" {
		t.Fatalf("sent %v, want the seed", got)
	}
	if got := m.prompt.Value(); got != "my own draft" {
		t.Fatalf("draft = %q, want the typed draft kept", got)
	}
}

func TestLaunchStaleStatusReadAfterARebindIsDropped(t *testing.T) {
	e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	m := e.resume(e.model("", false), "s1")
	staleGen := m.launchGen
	// The same session binds again; its own status read is still in flight.
	m.phase = phaseIdle
	m, cmd := m.beginEnrollmentAtLaunch(false)
	if m.launchGen == staleGen || cmd == nil {
		t.Fatalf("rebind did not start a new launch: gen %d -> %d", staleGen, m.launchGen)
	}
	mm, next := m.applyEnrollmentLaunchStatus(enrollmentLaunchStatusMsg{sessionID: m.sessionID, gen: staleGen, inventory: inventoryWith("available", "not_started")})
	if next != nil || mm.enrollment.busy {
		t.Fatal("a status read from before the rebind acted on the new launch")
	}
}

func TestLaunchPromptTypedDuringTheStatusReadIsSentWhenNothingIsNeeded(t *testing.T) {
	for _, state := range []string{"completed", "not_required"} {
		t.Run(state, func(t *testing.T) {
			e := newLaunchEnv(t, true, nil)
			e.mcp.inventory = inventoryWith("available", state)
			m := e.model("", false)
			m.sessionID, m.caps, m.phase = "s1", e.caps, phaseIdle
			m, readCmd := m.beginEnrollmentAtLaunch(false)
			m = typeText(t, m, "list my PRs")
			mm, cmd := m.submitPrompt()
			m = mm.(Model)
			if got := promptTexts(e.send); len(got) != 0 || !m.promptHeldForEnrollment {
				t.Fatalf("typed prompt not held during the read: sent %v held %t", got, m.promptHeldForEnrollment)
			}
			m = pump(m, cmd, readCmd)
			if got := promptTexts(e.send); len(got) != 1 || got[0] != "list my PRs" {
				t.Fatalf("sent prompts = %v, want the held prompt sent", got)
			}
			if m.pendingInitialPrompt != "" || m.promptHeldForEnrollment {
				t.Fatalf("held slot not consumed: %q", m.pendingInitialPrompt)
			}
		})
	}
}

func TestLaunchHeldPromptGoesBackToTheDraftWhenTheLatchBlocksConnecting(t *testing.T) {
	e := newLaunchEnv(t, true, nil)
	e.mcp.inventory = inventoryWith("available", "not_started")
	m := e.model("", false)
	m.launch.setDeclined(true)
	m.sessionID, m.caps, m.phase = "s1", e.caps, phaseIdle
	m, readCmd := m.beginEnrollmentAtLaunch(false)
	m = typeText(t, m, "list my PRs")
	mm, _ := m.submitPrompt()
	m = pump(mm.(Model), readCmd)
	if got := promptTexts(e.send); len(got) != 0 || m.prompt.Value() != "list my PRs" {
		t.Fatalf("sent %v, draft %q; want the prompt back in the draft", got, m.prompt.Value())
	}
}

func TestLaunchSecondTypedPromptWarningIsVisibleInTheNotice(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("seed prompt", false), "s1")
	m = typeText(t, m, "another")
	mm, _ := m.submitPrompt()
	m = mm.(Model)
	if !strings.Contains(stripANSIstr(m.idleFooterLeft()), "still connecting") {
		t.Fatalf("footer = %q, want the wait warning", stripANSIstr(m.idleFooterLeft()))
	}
	if m.prompt.Value() != "another" {
		t.Fatalf("draft = %q, want it kept", m.prompt.Value())
	}
}

// The new-session paths are driven through their real handlers: /clear,
// /models (carryover), /effort and a worktree switch each end in a connect.
func TestLaunchEveryRealSessionHandlerConnects(t *testing.T) {
	cases := []struct {
		name string
		msg  func(m Model) tea.Msg
		prep func(m Model) Model
	}{
		{"clear", func(m Model) tea.Msg {
			return clearSessionReadyMsg{ready: client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}, oldID: m.sessionID, token: m.clearRequestToken}
		}, func(m Model) Model {
			m.clearPending = &clearHandoff{sourceID: m.sessionID, token: m.clearRequestToken, sourcePhase: phaseIdle}
			m.phase = phaseConnecting
			return m
		}},
		{"models", func(m Model) tea.Msg {
			return modelSwitchReadyMsg{token: m.modelSwitchRequestToken, sourceID: m.sessionID, ready: client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}}
		}, func(m Model) Model { m.phase = phaseConnecting; return m }},
		{"effort", func(m Model) tea.Msg {
			return effortHandoffReadyMsg{token: m.modelSwitchRequestToken, sourceID: m.sessionID, targetID: "next", snapshot: client.SessionSnapshot{Capabilities: m.caps}}
		}, func(m Model) Model { m.phase = phaseConnecting; return m }},
		{"worktree", func(m Model) tea.Msg {
			return worktreeSwitchReadyMsg{ready: client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}, oldID: m.sessionID}
		}, func(m Model) Model { m.phase = phaseConnecting; return m }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
			m := e.initialBind(e.model("", false), "s1")
			before := e.control.connectCalls()
			m = tc.prep(m)
			mm, cmd := m.Update(tc.msg(m))
			m = pump(mm.(Model), cmd)
			if m.sessionID != "next" || e.control.connectCalls() != before+1 {
				t.Fatalf("session %q, connect calls %d -> %d", m.sessionID, before, e.control.connectCalls())
			}
		})
	}
}

func TestLaunchSessionsBrowserAdoptDecidesFromTheStatus(t *testing.T) {
	for _, tc := range []struct {
		state string
		want  int
	}{{"completed", 0}, {"not_started", 1}} {
		t.Run(tc.state, func(t *testing.T) {
			e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
			e.mcp.inventory = inventoryWith("available", tc.state)
			m := e.initialBind(e.model("", false), "s1")
			before := e.control.connectCalls()
			mm, cmd, _ := m.adoptAuthoritativeTranscript(client.SessionListItem{ID: "old", State: "idle"}, conversation{}, client.SessionSnapshot{Capabilities: e.caps})
			_ = pump(mm.(Model), cmd)
			if got := e.control.connectCalls() - before; got != tc.want {
				t.Fatalf("connect calls after adopting a %s session = %d, want %d", tc.state, got, tc.want)
			}
		})
	}
}

// The link rules are tested in client; this pins what the TUI does with a refusal.
func TestLaunchRefusesUnsafeLinks(t *testing.T) {
	for _, tc := range []struct {
		link string
		open bool
	}{{"file:///etc/passwd", false}, {"https://consent.example/x", true}} {
		t.Run(tc.link, func(t *testing.T) {
			e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) {
				return client.WorkspaceEnrollment{ID: "b1", Status: client.WorkspaceEnrollmentPending, PresentationURL: tc.link}, nil
			})
			m := e.initialBind(e.model("do the thing", false), "s1")
			if got := e.openedURLs(); tc.open != (len(got) == 1) {
				t.Fatalf("opened %v for %q", got, tc.link)
			}
			if refused := strings.Contains(m.workspaceEnrollmentNotice, "refused"); refused == tc.open {
				t.Fatalf("notice = %q", m.workspaceEnrollmentNotice)
			}
			if !tc.open {
				if got := promptTexts(e.send); len(got) != 1 {
					t.Fatalf("-p prompt not released: %v", got)
				}
			}
		})
	}
}

func TestLaunchReleasesTheSeedPromptOnEveryOutcome(t *testing.T) {
	cases := []struct {
		name    string
		status  bool
		inv     client.MCPConnectorInventory
		readErr error
		resume  bool
		openErr error
		connect func(int) (client.WorkspaceEnrollment, error)
	}{
		{name: "completed", status: true, inv: inventoryWith("available", "completed"), resume: true},
		{name: "not required", status: true, inv: inventoryWith("available", "not_required"), resume: true},
		{name: "read refused on resume", status: true, readErr: errors.New("refused"), resume: true},
		{name: "no status read on resume", resume: true},
		{name: "connected", connect: func(int) (client.WorkspaceEnrollment, error) { return connected("b1") }},
		{name: "failed", connect: func(int) (client.WorkspaceEnrollment, error) {
			return client.WorkspaceEnrollment{ID: "b1", Status: client.WorkspaceEnrollmentFailed}, nil
		}},
		{name: "cancelled", connect: func(int) (client.WorkspaceEnrollment, error) {
			return client.WorkspaceEnrollment{ID: "b1", Status: client.WorkspaceEnrollmentCancelled}, nil
		}},
		{name: "connect error", connect: func(int) (client.WorkspaceEnrollment, error) {
			return client.WorkspaceEnrollment{}, errors.New("rpc error: begin workspace enrollment")
		}},
		{name: "declined latch", connect: func(int) (client.WorkspaceEnrollment, error) { return connected("b1") }},
		{name: "timeout", connect: func(int) (client.WorkspaceEnrollment, error) {
			return client.WorkspaceEnrollment{}, context.DeadlineExceeded
		}},
		{name: "browser launch failure", openErr: errors.New("no browser"), connect: func(int) (client.WorkspaceEnrollment, error) {
			return pendingWithLink("b1"), nil
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newLaunchEnv(t, tc.status, tc.connect)
			if tc.status {
				e.mcp.inventory, e.mcp.err = tc.inv, tc.readErr
			}
			e.openErr = tc.openErr
			m := e.model("seed prompt", false)
			if tc.name == "declined latch" {
				m.launch.setDeclined(true)
			}
			if tc.resume {
				e.resume(m, "s1")
			} else {
				e.initialBind(m, "s1")
			}
			if got := promptTexts(e.send); len(got) != 1 || got[0] != "seed prompt" {
				t.Fatalf("sent prompts = %v, want the -p prompt exactly once", got)
			}
		})
	}
}

func TestLaunchSeedPromptWaitsWhileConsentIsPending(t *testing.T) {
	e := newLaunchEnv(t, false, func(n int) (client.WorkspaceEnrollment, error) {
		if n == 1 {
			return pendingWithLink("b1"), nil
		}
		return connected("b1")
	})
	m := e.initialBind(e.model("seed prompt", false), "s1")
	if got := promptTexts(e.send); len(got) != 0 {
		t.Fatalf("seed prompt sent while consent is pending: %v", got)
	}
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "seed prompt" {
		t.Fatalf("sent prompts after connecting = %v", got)
	}
}

func TestLaunchTypedPromptWaitsForAnAutomaticEnrollment(t *testing.T) {
	e := newLaunchEnv(t, false, func(n int) (client.WorkspaceEnrollment, error) {
		if n == 1 {
			return pendingWithLink("b1"), nil
		}
		return connected("b1")
	})
	m := e.initialBind(e.model("", false), "s1")
	m = typeText(t, m, "list my PRs")
	mm, cmd := m.submitPrompt()
	m = pump(mm.(Model), cmd)
	if got := promptTexts(e.send); len(got) != 0 {
		t.Fatalf("typed prompt sent while the enrollment is pending: %v", got)
	}
	if m.pendingInitialPrompt != "list my PRs" || !m.promptHeldForEnrollment || m.prompt.Value() != "" {
		t.Fatalf("held = %q (%t), draft %q", m.pendingInitialPrompt, m.promptHeldForEnrollment, m.prompt.Value())
	}
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "list my PRs" {
		t.Fatalf("sent prompts after connecting = %v", got)
	}
}

func TestLaunchServerTextIsSanitized(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) {
		return client.WorkspaceEnrollment{}, errors.New("rpc error: \x1b]0;pwned\x07\x1b[31mboom\x1b[0m\nline two")
	})
	m := e.initialBind(e.model("", false), "s1")
	for _, got := range []string{m.workspaceEnrollmentNotice, m.enrollment.err} {
		if strings.ContainsAny(got, "\x1b\x07\n") {
			t.Fatalf("unsanitized server text: %q", got)
		}
	}
	if !strings.Contains(m.workspaceEnrollmentNotice, "boom") {
		t.Fatalf("notice = %q", m.workspaceEnrollmentNotice)
	}
}

func TestLaunchStaleStatusReadIsIgnored(t *testing.T) {
	e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	m := e.initialBind(e.model("", false), "s2")
	calls := e.control.connectCalls()
	mm, cmd := m.applyEnrollmentLaunchStatus(enrollmentLaunchStatusMsg{sessionID: "old", inventory: inventoryWith("available", "not_started")})
	if cmd != nil || e.control.connectCalls() != calls || mm.sessionID != "s2" {
		t.Fatal("a status read for another session acted on this one")
	}
}

// oauthEnv is the older OAuth path: a pending enrollment is answered without a
// link on connect, and only a retry begins a new one with a fresh link.
func oauthEnv(t *testing.T) *launchEnv {
	e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) {
		return client.WorkspaceEnrollment{ID: "old", Status: client.WorkspaceEnrollmentPending}, nil
	})
	e.mcp.inventory = inventoryWith("available", "pending")
	e.control.retryFn = func() client.WorkspaceEnrollment { return pendingWithLink("fresh") }
	return e
}

func TestLaunchOAuthPendingWithoutALinkReleasesPromptsAndRefreshRetries(t *testing.T) {
	e := oauthEnv(t)
	m := e.resume(e.model("seed prompt", false), "s1")
	if len(e.openedURLs()) != 0 || m.enrollment.auto || m.enrollment.presentationDelivered {
		t.Fatalf("opened %v, enrollment %+v", e.openedURLs(), m.enrollment)
	}
	if !strings.Contains(m.workspaceEnrollmentNotice, "isn't available") || !strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh") {
		t.Fatalf("notice = %q", m.workspaceEnrollmentNotice)
	}
	if got := promptTexts(e.send); len(got) != 1 {
		t.Fatalf("-p prompt not released: %v", got)
	}
	mm, cmd := m.runMCPRefresh()
	m = pump(mm.(Model), cmd)
	if e.control.retries != 1 || e.control.cancels != 0 {
		t.Fatalf("retries %d, cancels %d; want the refresh to retry", e.control.retries, e.control.cancels)
	}
	if got := e.openedURLs(); len(got) != 1 || got[0] != "https://consent.example/fresh" {
		t.Fatalf("opened %v, want the new link once", got)
	}
}

func TestLaunchOAuthExplicitRefreshWithoutALinkThenRetries(t *testing.T) {
	e := oauthEnv(t)
	e.mcp.err = errors.New("refused") // a resume whose status cannot be read: only the hint shows
	m := e.resume(e.model("", false), "s1")
	if e.control.connectCalls() != 0 {
		t.Fatalf("connect calls = %d", e.control.connectCalls())
	}
	mm, cmd := m.runMCPRefresh()
	m = pump(mm.(Model), cmd)
	if len(e.openedURLs()) != 0 || !strings.Contains(m.workspaceEnrollmentNotice, "isn't available") || e.control.retries != 0 {
		t.Fatalf("first refresh: opened %v, notice %q", e.openedURLs(), m.workspaceEnrollmentNotice)
	}
	mm, cmd = m.runMCPRefresh()
	_ = pump(mm.(Model), cmd)
	if e.control.retries != 1 || len(e.openedURLs()) != 1 {
		t.Fatalf("second refresh: retries %d, opened %v", e.control.retries, e.openedURLs())
	}
}

func TestLaunchReplacementEnrollmentResetsTheUnpresentedMark(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	e.control.retryFn = func() client.WorkspaceEnrollment { return pendingWithLink("fresh") }
	m := e.initialBind(e.model("", false), "s1")
	m.enrollment = workspaceEnrollmentState{ID: "b1", Status: client.WorkspaceEnrollmentPending, busy: true, presentationDelivered: true, unpresented: true}
	mm, _ := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: checkAction, sessionID: m.sessionID, targetEnrollmentID: "b1", gen: m.enrollment.controlGen,
		result: client.WorkspaceEnrollment{ID: "b2", Status: client.WorkspaceEnrollmentPending},
	})
	m = mm.(Model)
	if m.enrollment.ID != "b2" || m.enrollment.unpresented {
		t.Fatalf("enrollment = %+v, want b2 with the mark cleared", m.enrollment)
	}
	mm2, cmd := m.runMCPRefresh()
	_ = pump(mm2.(Model), cmd)
	if e.control.retries != 1 {
		t.Fatalf("retries = %d, want the refresh the notice promises to retry", e.control.retries)
	}
}

func TestLaunchSeedKeepsAStagedPasteDraftIntact(t *testing.T) {
	e := newLaunchEnv(t, false, func(n int) (client.WorkspaceEnrollment, error) {
		if n == 1 {
			return pendingWithLink("b1"), nil
		}
		return connected("b1")
	})
	m := e.initialBind(e.model("seed prompt", false), "s1")
	m.stagedPastes = map[string]string{"[Pasted text #1]": "pasted bytes"}
	m.nextPasteN = 1
	m.prompt.Rewrite("mine [Pasted text #1]")
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	got := promptTexts(e.send)
	if len(got) != 1 || got[0] != "seed prompt" {
		t.Fatalf("sent %v, want only the seed without the paste", got)
	}
	if m.prompt.Value() != "mine [Pasted text #1]" || m.stagedPastes["[Pasted text #1]"] != "pasted bytes" || m.nextPasteN != 1 {
		t.Fatalf("draft %q, pastes %v, n %d; want them untouched", m.prompt.Value(), m.stagedPastes, m.nextPasteN)
	}
}

// bindWithoutRead binds sessionID the way applySessionReady does for a client
// with no status read, and returns the connect command without running it.
func (e *launchEnv) bindWithoutRead(m Model, sessionID string) (Model, tea.Cmd) {
	e.t.Helper()
	m.sessionID, m.caps, m.phase = sessionID, e.caps, phaseIdle
	return m.beginEnrollmentAtLaunch(true)
}

// switchReady is the successor-ready message of /clear or /models, after the
// handoff state the real handler expects is in place.
func switchReady(kind string, m Model) (Model, tea.Msg) {
	ready := client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}
	if kind == "clear" {
		m.clearPending = &clearHandoff{sourceID: m.sessionID, token: m.clearRequestToken, sourcePhase: phaseIdle}
		m.phase = phaseConnecting
		return m, clearSessionReadyMsg{ready: ready, oldID: m.sessionID, token: m.clearRequestToken}
	}
	m.phase = phaseConnecting
	return m, modelSwitchReadyMsg{token: m.modelSwitchRequestToken, sourceID: m.sessionID, ready: ready}
}

func pendingThenConnected(n int) (client.WorkspaceEnrollment, error) {
	if n == 1 {
		return pendingWithLink("b1"), nil
	}
	return connected("b1")
}

func TestLaunchHeldTypedPromptReturnsToTheDraftOnASessionSwitch(t *testing.T) {
	for _, kind := range []string{"clear", "models"} {
		t.Run(kind, func(t *testing.T) {
			e := newLaunchEnv(t, false, pendingThenConnected)
			m := e.initialBind(e.model("", false), "s1")
			m = typeText(t, m, "list my PRs")
			mm, _ := m.submitPrompt()
			m = mm.(Model)
			if !m.promptHeldForEnrollment {
				t.Fatal("typed prompt was not held")
			}
			m, msg := switchReady(kind, m)
			mm, cmd := m.Update(msg)
			m = pump(mm.(Model), cmd)
			if m.sessionID != "next" {
				t.Fatalf("session = %q", m.sessionID)
			}
			if got := promptTexts(e.send); len(got) != 0 {
				t.Fatalf("held prompt was sent to a session: %v", got)
			}
			if m.prompt.Value() != "list my PRs" || m.promptHeldForEnrollment || m.pendingInitialPrompt != "" {
				t.Fatalf("draft %q, held %t (%q); want the text back in the draft", m.prompt.Value(), m.promptHeldForEnrollment, m.pendingInitialPrompt)
			}
		})
	}
}

func TestLaunchReplacedAutomaticEnrollmentReleasesPrompts(t *testing.T) {
	e := newLaunchEnv(t, false, pendingThenConnected)
	m := e.initialBind(e.model("seed prompt", false), "s1")
	if !m.enrollment.auto || len(promptTexts(e.send)) != 0 {
		t.Fatalf("setup: auto %t, sent %v", m.enrollment.auto, promptTexts(e.send))
	}
	m.enrollment.busy = true
	mm, cmd := m.applyWorkspaceEnrollment(workspaceEnrollmentMsg{
		action: checkAction, sessionID: m.sessionID, targetEnrollmentID: "b1", gen: m.enrollment.controlGen,
		result: client.WorkspaceEnrollment{ID: "b2", Status: client.WorkspaceEnrollmentPending},
	})
	m = pump(mm.(Model), cmd)
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "seed prompt" {
		t.Fatalf("sent %v, want the seed released", got)
	}
	if m.enrollment.auto || !strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh") {
		t.Fatalf("auto %t, notice %q", m.enrollment.auto, m.workspaceEnrollmentNotice)
	}
}

func TestLaunchNoDisplayShowsTheLinkAgainOnARebind(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("", true), "s1")
	m = e.bindNew(m, "s2")
	m = e.bindNew(m, "s1b")
	const link = "https://consent.example/b1"
	if len(e.openedURLs()) != 0 {
		t.Fatalf("opened %v without a display", e.openedURLs())
	}
	if m.enrollment.link != link || !strings.Contains(m.workspaceEnrollmentNotice, link) {
		t.Fatalf("link %q, notice %q; want the link shown again", m.enrollment.link, m.workspaceEnrollmentNotice)
	}
	_, cmd, handled := m.promptKey(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl})
	if !handled || cmd == nil {
		t.Fatalf("copy key: handled %t, cmd %v", handled, cmd != nil)
	}
}

func TestLaunchAlreadyOpenedEnrollmentReleasesPromptsWithAHint(t *testing.T) {
	for _, tc := range []struct{ name, seed, typed string }{
		{name: "seed", seed: "seed prompt"},
		{name: "typed", typed: "list my PRs"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLaunchEnv(t, false, pendingThenConnected)
			m := e.model(tc.seed, false)
			m.launch.markOpened("b1")
			m, cmd := e.bindWithoutRead(m, "s1")
			if tc.typed != "" {
				m = typeText(t, m, tc.typed)
				mm, _ := m.submitPrompt()
				m = mm.(Model)
			}
			m = pump(m, cmd)
			if len(e.openedURLs()) != 0 {
				t.Fatalf("opened %v a second time", e.openedURLs())
			}
			if m.enrollment.auto || !strings.Contains(m.workspaceEnrollmentNotice, "/mcp-refresh") {
				t.Fatalf("auto %t, notice %q", m.enrollment.auto, m.workspaceEnrollmentNotice)
			}
			if tc.seed != "" {
				if got := promptTexts(e.send); len(got) != 1 || got[0] != tc.seed {
					t.Fatalf("sent %v, want the seed released", got)
				}
			} else if got := promptTexts(e.send); len(got) != 0 || m.prompt.Value() != tc.typed {
				t.Fatalf("sent %v, draft %q; want the typed prompt back in the draft", got, m.prompt.Value())
			}
		})
	}
}

func TestLaunchDeclinedObservedEnrollmentReturnsTheTypedPrompt(t *testing.T) {
	e := newLaunchEnv(t, true, pendingThenConnected)
	e.mcp.inventory = inventoryWith("available", "pending")
	m := e.model("", false)
	m.launch.setDeclined(true)
	m.sessionID, m.caps, m.phase = "s1", e.caps, phaseIdle
	m, readCmd := m.beginEnrollmentAtLaunch(false)
	m = typeText(t, m, "list my PRs")
	mm, _ := m.submitPrompt()
	m = pump(mm.(Model), readCmd)
	if m.prompt.Value() != "list my PRs" || m.enrollment.auto {
		t.Fatalf("draft %q, auto %t; want the prompt back in the draft", m.prompt.Value(), m.enrollment.auto)
	}
	// The poll later reports connected: the returned prompt must not be sent.
	m = pump(m, func() tea.Msg {
		return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
	})
	if got := promptTexts(e.send); len(got) != 0 {
		t.Fatalf("sent %v after the poll connected", got)
	}
}

func TestLaunchSeedReleasedDuringALiveRunWaitsForItsEnd(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	m := e.initialBind(e.model("", false), "s1")
	m = startRunning(t, m, "first")
	m.pendingInitialPrompt = "seed prompt"
	m, cmd := m.releaseLaunchPrompts()
	_ = cmd
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "first" {
		t.Fatalf("sent %v, want only the live run's prompt", got)
	}
	if len(m.queued) != 1 || m.queued[0] != "seed prompt" {
		t.Fatalf("queued = %v, want the seed on the follow-up queue", m.queued)
	}
	mm, cmd := m.Update(client.ResultMsg{Stop: "end_turn"})
	runBatchLeaves(cmd)
	_ = mm
	if got := promptTexts(e.send); len(got) != 2 || got[1] != "seed prompt" {
		t.Fatalf("sent %v, want the seed after the run ended", got)
	}
}

func TestLaunchSeedReleasedWhileARunAwaitsMCPSignInIsQueued(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	m := e.initialBind(e.model("", false), "s1")
	m = startRunning(t, m, "first")
	m.phase = phaseAuthorizing
	m.pendingInitialPrompt = "seed prompt"
	m, _ = m.releaseLaunchPrompts()
	if got := promptTexts(e.send); len(got) != 1 || got[0] != "first" {
		t.Fatalf("sent %v, want no second run over the parked one", got)
	}
	if len(m.queued) != 1 || m.queued[0] != "seed prompt" {
		t.Fatalf("queued = %v, want the seed on the follow-up queue", m.queued)
	}
	m.phase = phaseRunning
	_, cmd := m.Update(client.ResultMsg{Stop: "end_turn"})
	runBatchLeaves(cmd)
	if got := promptTexts(e.send); len(got) != 2 || got[1] != "seed prompt" {
		t.Fatalf("sent %v, want the seed after the run ended", got)
	}
}

func TestLaunchActiveRunRefusalShowsTheHintAndReleasesPrompts(t *testing.T) {
	activeRun := errors.New("rpc error: code = FailedPrecondition desc = session has an active run")
	for _, tc := range []struct {
		name    string
		running bool
	}{{"idle", false}, {"local run live", true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLaunchEnv(t, true, func(int) (client.WorkspaceEnrollment, error) { return client.WorkspaceEnrollment{}, activeRun })
			m := e.model("seed prompt", false)
			m.sessionID, m.caps, m.phase = "s1", e.caps, phaseIdle
			m, readCmd := m.beginEnrollmentAtLaunch(false)
			if tc.running {
				m.phase = phaseRunning
			}
			m = pump(m, readCmd)
			if e.control.connectCalls() != 1 {
				t.Fatalf("connect calls = %d, want exactly one", e.control.connectCalls())
			}
			if m.enrollment.auto || m.workspaceEnrollmentNotice != resumeEnrollmentHint {
				t.Fatalf("auto %t, notice %q; want the hint", m.enrollment.auto, m.workspaceEnrollmentNotice)
			}
			got := promptTexts(e.send)
			if tc.running {
				if len(got) != 0 || len(m.queued) != 1 || m.queued[0] != "seed prompt" {
					t.Fatalf("sent %v, queued %v; want the seed queued behind the run", got, m.queued)
				}
			} else if len(got) != 1 || got[0] != "seed prompt" {
				t.Fatalf("sent %v, want the seed released", got)
			}
		})
	}
}

func TestLaunchSeedWaitsForAPendingClearAndGoesToTheNewSession(t *testing.T) {
	for _, outcome := range []string{"connected", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			e := newLaunchEnv(t, false, pendingThenConnected)
			m := e.initialBind(e.model("seed prompt", false), "s1")
			m.clearPending = &clearHandoff{sourceID: "s1", token: m.clearRequestToken, sourcePhase: phaseIdle}
			m.phase = phaseConnecting
			// The enrollment connects while the clear is pending.
			m = pump(m, func() tea.Msg {
				return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
			})
			if got := promptTexts(e.send); len(got) != 0 {
				t.Fatalf("seed sent to the session being cleared: %v", got)
			}
			if m.pendingInitialPrompt != "seed prompt" {
				t.Fatalf("seed = %q, want it kept for the next session", m.pendingInitialPrompt)
			}
			var msg tea.Msg
			if outcome == "connected" {
				msg = clearSessionReadyMsg{ready: client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}, oldID: "s1", token: m.clearRequestToken}
			} else {
				msg = clearSessionFailedMsg{sourceID: "s1", token: m.clearRequestToken, err: errors.New("boom")}
			}
			mm, cmd := m.Update(msg)
			m = pump(mm.(Model), cmd)
			got := promptTexts(e.send)
			if outcome == "connected" {
				if m.sessionID != "next" || len(got) != 1 || got[0] != "seed prompt" {
					t.Fatalf("session %q, sent %v; want the seed sent once to the new session", m.sessionID, got)
				}
				return
			}
			if len(got) != 1 || got[0] != "seed prompt" || m.pendingInitialPrompt != "" || m.sessionID != "s1" {
				t.Fatalf("session %q, sent %v, seed %q; want the seed sent once to the source session", m.sessionID, got, m.pendingInitialPrompt)
			}
		})
	}
}

func TestLaunchCancelledConnectOfAnEarlierBindIsDropped(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return connected("b1") })
	m := e.model("", false)
	m, firstConnect := e.bindWithoutRead(m, "s1") // A
	m, _ = e.bindWithoutRead(m, "s2")             // B
	m, thirdConnect := e.bindWithoutRead(m, "s1") // A again
	// The first A's connect was cancelled by the rebinds; its reply arrives late.
	mm, _ := m.Update(firstConnect())
	m = mm.(Model)
	if !m.enrollment.busy {
		t.Fatal("a cancelled connect of an earlier bind finished the current one")
	}
	m = pump(m, thirdConnect)
	if m.enrollment.Status != client.WorkspaceEnrollmentConnected || m.enrollment.busy {
		t.Fatalf("enrollment = %+v, want the current connect completed", m.enrollment)
	}
}

func TestRightClickDoesNotCopyTheConnectLink(t *testing.T) {
	e := newLaunchEnv(t, false, func(int) (client.WorkspaceEnrollment, error) { return pendingWithLink("b1"), nil })
	m := e.initialBind(e.model("", true), "s1")
	if m.enrollment.link == "" {
		t.Fatal("no link shown")
	}
	_, cmd := pressMouse(m, tea.MouseRight, 40, 5)
	if cmd != nil {
		if _, ok := osc52Payload(collectLeaves(cmd)); ok {
			t.Fatal("right-click copied the connect link")
		}
	}
	// The copy key still does.
	if _, cmd, handled := m.promptKey(tea.KeyPressMsg{Code: 'y', Mod: tea.ModCtrl}); !handled || cmd == nil {
		t.Fatal("copy key no longer copies the link")
	}
}

// switchingModel is a bound session with a -p seed waiting for consent and a
// session switch in flight (phaseConnecting), as /clear, /models, /effort and a
// worktree switch leave it.
func switchingModel(t *testing.T, e *launchEnv, kind string) Model {
	t.Helper()
	m := e.initialBind(e.model("seed prompt", false), "s1")
	if kind == "clear" {
		m.clearPending = &clearHandoff{sourceID: "s1", token: m.clearRequestToken, sourcePhase: phaseIdle}
	}
	m.phase = phaseConnecting
	return m
}

func TestLaunchSeedSurvivesAnEnrollmentThatEndsDuringASwitch(t *testing.T) {
	for _, tc := range []struct {
		name string
		msg  func() workspaceEnrollmentMsg
	}{
		{"denied", func() workspaceEnrollmentMsg {
			return workspaceEnrollmentMsg{action: checkAction, targetEnrollmentID: "b1", result: client.WorkspaceEnrollment{ID: "b1", Status: client.WorkspaceEnrollmentDenied}}
		}},
		{"failed", func() workspaceEnrollmentMsg {
			return workspaceEnrollmentMsg{action: checkAction, targetEnrollmentID: "b1", result: client.WorkspaceEnrollment{ID: "b1", Status: client.WorkspaceEnrollmentFailed}}
		}},
		{"timeout", func() workspaceEnrollmentMsg {
			return workspaceEnrollmentMsg{action: checkAction, targetEnrollmentID: "b1", err: context.DeadlineExceeded}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newLaunchEnv(t, false, pendingThenConnected)
			m := switchingModel(t, e, "clear")
			reply := tc.msg()
			reply.sessionID, reply.gen = m.sessionID, m.enrollment.controlGen
			m.enrollment.busy = true
			m = pump(m, func() tea.Msg { return reply })
			if got := promptTexts(e.send); len(got) != 0 || len(m.queued) != 0 || m.pendingInitialPrompt != "seed prompt" {
				t.Fatalf("sent %v, queued %v, seed %q; want the seed kept for the new session", got, m.queued, m.pendingInitialPrompt)
			}
			mm, cmd := m.Update(clearSessionReadyMsg{ready: client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}, oldID: "s1", token: m.clearRequestToken})
			m = pump(mm.(Model), cmd)
			if got := promptTexts(e.send); m.sessionID != "next" || len(got) != 1 || got[0] != "seed prompt" {
				t.Fatalf("session %q, sent %v; want the seed sent once to the new session", m.sessionID, got)
			}
		})
	}
}

func TestLaunchSeedSurvivesAnEnrollmentThatConnectsDuringAModelFork(t *testing.T) {
	for _, outcome := range []string{"ready", "failed"} {
		t.Run(outcome, func(t *testing.T) {
			e := newLaunchEnv(t, false, pendingThenConnected)
			m := switchingModel(t, e, "models")
			m = pump(m, func() tea.Msg {
				return workspaceEnrollmentPollTickMsg{sessionID: m.sessionID, enrollmentID: m.enrollment.ID, gen: m.enrollment.controlGen}
			})
			if got := promptTexts(e.send); len(got) != 0 || len(m.queued) != 0 || m.pendingInitialPrompt != "seed prompt" {
				t.Fatalf("sent %v, queued %v, seed %q; want the seed kept", got, m.queued, m.pendingInitialPrompt)
			}
			var msg tea.Msg = modelSwitchReadyMsg{token: m.modelSwitchRequestToken, sourceID: "s1", ready: client.SessionReadyMsg{SessionID: "next", Capabilities: m.caps}}
			if outcome == "failed" {
				msg = modelSwitchFailedMsg{token: m.modelSwitchRequestToken, sourceID: "s1", model: "x", err: errors.New("boom")}
			}
			mm, cmd := m.Update(msg)
			m = pump(mm.(Model), cmd)
			want := "next"
			if outcome == "failed" {
				want = "s1"
			}
			if got := promptTexts(e.send); m.sessionID != want || len(got) != 1 || got[0] != "seed prompt" {
				t.Fatalf("session %q, sent %v; want the seed sent once to %q", m.sessionID, got, want)
			}
		})
	}
}
