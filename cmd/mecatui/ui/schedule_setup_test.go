package ui

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/stacklok/mecatl/cmd/mecatui/client"
)

var setupHorizon = time.Date(2027, 1, 31, 0, 0, 0, 0, time.UTC)

func setupCaps() client.Capabilities {
	return client.Capabilities{Scheduling: true, ScheduleSetup: true}
}

func openedSetupSchedule(t *testing.T, fs *fakeScheduleLister, caps client.Capabilities) (Model, *scheduleState) {
	t.Helper()
	m := newScheduleModel(t, newScheduleConv(caps), fs, caps)
	mm, cmd := m.runSchedule()
	m = feedCmd(t, mm.(Model), cmd)
	s := m.modal.(*scheduleState)
	_ = m.View()
	return m, s
}

func setupRow(name, state, digest string) client.Schedule {
	row := sampleSchedule(name)
	row.Setup = &client.ScheduleSetup{State: state, Digest: digest}
	if state == client.ScheduleSetupSetUp || state == client.ScheduleSetupExpired {
		row.Setup.Horizon = setupHorizon
	}
	return row
}

func setupServerErr(code codes.Code, reason string) error {
	st, err := status.New(code, "refused").WithDetails(&errdetails.ErrorInfo{Domain: "mecatl.stacklok.com", Reason: reason})
	if err != nil {
		panic(err)
	}
	return st.Err()
}

func wantBody(t *testing.T, body string, wants ...string) {
	t.Helper()
	plain := stripANSIstr(body)
	flat := strings.Join(strings.Fields(plain), " ")
	for _, want := range wants {
		if !strings.Contains(flat, want) {
			t.Fatalf("body lacks %q:\n%s", want, plain)
		}
	}
}

func enter() tea.KeyPressMsg  { return tea.KeyPressMsg{Code: tea.KeyEnter} }
func escape() tea.KeyPressMsg { return tea.KeyPressMsg{Code: tea.KeyEscape} }

// fillCreate fills the create form with a valid schedule and submits it.
func fillCreate(t *testing.T, m Model, s *scheduleState) Model {
	t.Helper()
	m = scheduleRune(t, m, "c")
	s.form.name.Value(new("nightly"))
	s.form.prompt.Value(new("summarize the open issues"))
	s.form.trigger.Value(new("0 9 * * *"))
	m = scheduleFocus(t, m, s, scheduleSubmit)
	return scheduleKey(t, m, enter())
}

// TestScheduleCreateThenSetUp: creating a schedule opens the review of the
// version the server saved, which shows what is authorized; confirming sets
// it up with that version's digest and shows the horizon and left-out servers.
func TestScheduleCreateThenSetUp(t *testing.T) {
	fs := &fakeScheduleLister{
		createSetup: &client.ScheduleSetup{State: client.ScheduleSetupNotSetUp, Digest: "1:created"},
		setUp:       client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, LeftOut: []string{"jira"}, Digest: "1:created"},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = fillCreate(t, m, s)
	if fs.createCalls != 1 || s.view != scheduleSetup || fs.setUpCalls != 0 {
		t.Fatalf("after create: creates=%d view=%v setups=%d; want the review before any setup", fs.createCalls, s.view, fs.setUpCalls)
	}
	wantBody(t, scheduleBody(t, s, 100, 40),
		"set up schedule — nightly", "Created nightly", "You are authorizing", "summarize the open issues",
		"trigger: cron: 0 9 * * * (UTC)", "permission mode: plan", "runs may change things: no",
		"the most runs may use: the gateway servers", "currently: not set up", "enter: set up")

	m = scheduleKey(t, m, enter())
	if fs.setUpCalls != 1 || !slices.Equal(fs.setUpDigests, []string{"1:created"}) || s.setup.phase != setupDone {
		t.Fatalf("setup calls=%d digests=%v phase=%v", fs.setUpCalls, fs.setUpDigests, s.setup.phase)
	}
	wantBody(t, scheduleBody(t, s, 100, 40), "set up nightly until 2027-01-31 00:00 UTC", "Left out: jira", "renew to bring them in")
	m = scheduleKey(t, m, escape())
	if s.view != schedulePanel || !strings.Contains(s.notice, "set up nightly until") {
		t.Fatalf("back from the result: view=%v notice=%q", s.view, s.notice)
	}
	_ = m
}

// TestScheduleSetupFailureCanBeRetried: a failed setup keeps the schedule,
// says it can be retried, and is retried from the review or from the list,
// never by creating again.
func TestScheduleSetupFailureCanBeRetried(t *testing.T) {
	fs := &fakeScheduleLister{
		createSetup: &client.ScheduleSetup{State: client.ScheduleSetupNotSetUp, Digest: "1:created"},
		setUp:       client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:created"},
		setUpErrs:   []error{errors.New("gateway unreachable"), setupServerErr(codes.Unavailable, "identity_broker_unavailable")},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = fillCreate(t, m, s)
	m = scheduleKey(t, m, enter())
	if s.setup.phase != setupReviewing || !strings.Contains(s.setup.err, "gateway unreachable") {
		t.Fatalf("after a failed setup: phase=%v err=%q", s.setup.phase, s.setup.err)
	}
	wantBody(t, scheduleBody(t, s, 100, 40), "setup failed", "set it up again to retry", "enter: retry")
	m = scheduleKey(t, m, enter())
	if fs.setUpCalls != 2 || s.setup.phase != setupReviewing {
		t.Fatalf("retry from the review: calls=%d phase=%v", fs.setUpCalls, s.setup.phase)
	}

	// Leave, then retry from the schedule in the list.
	m = scheduleKey(t, m, escape())
	if s.view != schedulePanel || !strings.Contains(stripANSIstr(scheduleBody(t, s, 140, 30)), "needs setup (not set up)") {
		t.Fatalf("the list does not show the schedule needing setup:\n%s", stripANSIstr(scheduleBody(t, s, 140, 30)))
	}
	m = scheduleRune(t, m, "s")
	m = scheduleKey(t, m, enter())
	if fs.setUpCalls != 3 || fs.createCalls != 1 || s.setup.phase != setupDone {
		t.Fatalf("retry from the list: setups=%d creates=%d phase=%v", fs.setUpCalls, fs.createCalls, s.setup.phase)
	}
	_ = m
}

// TestScheduleSetupDigestMismatchRefreshes: a setup refused because the
// schedule changed since its review reads it again and shows the new version
// instead of retrying; only the owner's next confirmation sets it up.
func TestScheduleSetupDigestMismatchRefreshes(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupChangedSinceSetup, "1:old")},
		setUp:     client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:new"},
		setUpErrs: []error{setupServerErr(codes.FailedPrecondition, "failed_precondition")},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	wantBody(t, scheduleBody(t, s, 100, 40), "currently: changed since setup", "run the tests")

	changed := setupRow("nightly", client.ScheduleSetupChangedSinceSetup, "1:new")
	changed.Spec.Prompt = "delete the stale branches"
	changed.Spec.Mutating = true
	fs.schedules = []client.Schedule{changed}
	m = scheduleKey(t, m, enter())
	if fs.setUpCalls != 1 || s.setup.phase != setupReviewing || s.setup.sched.Setup.Digest != "1:new" {
		t.Fatalf("after a stale refusal: setups=%d phase=%v digest=%q", fs.setUpCalls, s.setup.phase, s.setup.sched.Setup.Digest)
	}
	wantBody(t, scheduleBody(t, s, 100, 40), "The server refused the setup", "holds now", "delete the stale branches", "runs may change things: yes")
	m = scheduleKey(t, m, enter())
	if !slices.Equal(fs.setUpDigests, []string{"1:old", "1:new"}) || s.setup.phase != setupDone {
		t.Fatalf("digests=%v phase=%v; want the reviewed new version set up", fs.setUpDigests, s.setup.phase)
	}
	_ = m
}

// TestScheduleRenewAndRevoke: a set-up schedule shows its horizon, renews
// through the same review, and is revoked after confirmation.
func TestScheduleRenewAndRevoke(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules:    []client.Schedule{setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")},
		setUp:        client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon.Add(24 * time.Hour), Digest: "1:abc"},
		setUpRenewal: true,
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	wantBody(t, scheduleBody(t, s, 160, 30), "set up until 2027-01-31 00:00", "s: set up/renew", "x: revoke", "e: edit")
	m = scheduleRune(t, m, "s")
	wantBody(t, scheduleBody(t, s, 100, 40), "renew schedule — nightly", "currently: set up until 2027-01-31 00:00 UTC", "enter: renew")
	m = scheduleKey(t, m, enter())
	wantBody(t, scheduleBody(t, s, 100, 40), "renewed nightly until 2027-02-01 00:00 UTC", "No gateway servers were left out")
	m = scheduleKey(t, m, enter())
	if s.view != schedulePanel {
		t.Fatalf("view after the result = %v", s.view)
	}

	m = scheduleRune(t, m, "x")
	if s.view != scheduleConfirm {
		t.Fatalf("x did not ask to confirm: view=%v err=%q", s.view, s.actionErr)
	}
	wantBody(t, scheduleBody(t, s, 100, 30), "revoke schedule grant", "revoke the grant of nightly", "enter: revoke")
	fs.schedules = []client.Schedule{setupRow("nightly", client.ScheduleSetupRevoked, "1:abc")}
	m = scheduleKey(t, m, enter())
	if fs.revokeCalls != 1 || fs.lastRevokeName != "nightly" || fs.deleteCalls != 0 || !strings.Contains(s.notice, "revoked the grant of nightly") {
		t.Fatalf("revoke: calls=%d name=%q deletes=%d notice=%q", fs.revokeCalls, fs.lastRevokeName, fs.deleteCalls, s.notice)
	}

	// Once revoked, there is nothing left to revoke.
	wantBody(t, scheduleBody(t, s, 160, 30), "needs setup (revoked)")
	m = scheduleRune(t, m, "x")
	if s.view != schedulePanel || fs.revokeCalls != 1 || !strings.Contains(s.notice, "holds no grant to revoke") {
		t.Fatalf("revoke of a revoked schedule: view=%v calls=%d notice=%q", s.view, fs.revokeCalls, s.notice)
	}
	_ = m
}

// TestScheduleNeedsSetupBadgeAndKey: every state other than set_up, an
// unknown one included, shows as needing setup with its remedy, and s opens
// its review.
func TestScheduleNeedsSetupBadgeAndKey(t *testing.T) {
	for state, remedy := range map[string]string{
		client.ScheduleSetupNotSetUp:          "not set up; its runs cannot act for you",
		client.ScheduleSetupChangedSinceSetup: "changed since setup in what its runs do",
		client.ScheduleSetupGrantLost:         "grant lost: the identity broker no longer holds it",
		client.ScheduleSetupExpired:           "expired at 2027-01-31 00:00 UTC",
		client.ScheduleSetupRevoked:           "revoked; set it up again to restore it",
		"future_state":                        "future_state: not recognised, so treated as not set up",
	} {
		t.Run(state, func(t *testing.T) {
			fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", state, "1:abc")}}
			m, s := openedSetupSchedule(t, fs, setupCaps())
			wantBody(t, scheduleBody(t, s, 160, 30), "needs setup ("+scheduleSetupLabel(state)+")")
			wantBody(t, scheduleSetupDetailText(s.schedules[0], true, false), remedy, "press s to set it up")
			m = scheduleRune(t, m, "s")
			if s.view != scheduleSetup || s.setup.sched.Spec.Name != "nightly" {
				t.Fatalf("s did not open the review: view=%v err=%q", s.view, s.actionErr)
			}
			_ = m
		})
	}
}

// TestScheduleSetupNeedsTheFeature: without schedule_setup nothing offers
// setup or revocation, and asking says why.
func TestScheduleSetupNeedsTheFeature(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules:   []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
		createSetup: &client.ScheduleSetup{State: client.ScheduleSetupNotSetUp, Digest: "1:created"},
	}
	m, s := openedSetupSchedule(t, fs, scheduleCaps())
	body := stripANSIstr(scheduleBody(t, s, 160, 30))
	if strings.Contains(body, "s: set up") || strings.Contains(body, "x: revoke") {
		t.Fatalf("setup offered without the feature:\n%s", body)
	}
	wantBody(t, scheduleSetupDetailText(s.schedules[0], false, false), scheduleSetupUnavailableText)
	for _, k := range []string{"s", "x"} {
		m = scheduleRune(t, m, k)
		if s.view != schedulePanel || s.notice != scheduleSetupUnavailableText || s.actionErr != "" {
			t.Fatalf("%s without the feature: view=%v notice=%q err=%q", k, s.view, s.notice, s.actionErr)
		}
	}
	m = fillCreate(t, m, s)
	if fs.createCalls != 1 || s.view != schedulePanel || fs.setUpCalls != 0 || fs.revokeCalls != 0 {
		t.Fatalf("create without the feature: view=%v setups=%d", s.view, fs.setUpCalls)
	}
	// A server that reports no setup status shows none.
	if strings.Contains(scheduleRowText(sampleSchedule("plain")), "setup") || scheduleSetupDetailText(sampleSchedule("plain"), false, false) != "" {
		t.Fatal("a schedule without a setup status shows one")
	}
	_ = m
}

// TestScheduleSetupUnavailableRefusal: a server that advertises the feature
// but refuses with schedule_setup_unavailable says so.
func TestScheduleSetupUnavailableRefusal(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
		setUpErrs: []error{setupServerErr(codes.FailedPrecondition, "schedule_setup_unavailable")},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	m = scheduleKey(t, m, enter())
	if fs.setUpCalls != 1 || s.setup.phase != setupReviewing || !strings.Contains(s.setup.err, "not available on this server") {
		t.Fatalf("unavailable: calls=%d phase=%v err=%q", fs.setUpCalls, s.setup.phase, s.setup.err)
	}
	_ = m
}

// TestScheduleEditSetsUpAgain: editing a set-up schedule keeps the fields
// the form does not author and, when what its runs do changed, reviews the
// saved version for setup again; an edit that keeps it set up does not.
func TestScheduleEditSetsUpAgain(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules:   []client.Schedule{setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")},
		createSetup: &client.ScheduleSetup{State: client.ScheduleSetupChangedSinceSetup, Digest: "1:edited"},
		setUp:       client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:edited"},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "e")
	if s.view != scheduleCreate || s.form.editing == nil || s.form.focusIdx != schedulePrompt || s.form.prompt.GetValue().(string) != "run the tests" || s.form.trigger.GetValue().(string) != "0 9 * * *" {
		t.Fatalf("edit form: view=%v focus=%d prompt=%q", s.view, s.form.focusIdx, s.form.prompt.GetValue())
	}
	wantBody(t, scheduleBody(t, s, 100, 40), "edit schedule nightly", "[Save]")
	for range scheduleControlCount * 2 {
		m = scheduleKey(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
		if s.form.focusIdx == scheduleName {
			t.Fatal("an edit's name took focus")
		}
	}
	s.form.prompt.Value(new("delete the stale branches"))
	m = scheduleFocus(t, m, s, scheduleSubmit)
	m = scheduleKey(t, m, enter())
	if fs.updateCalls != 1 || fs.createCalls != 0 || fs.updated.Prompt != "delete the stale branches" || fs.updated.Profile != "no-fs" || fs.updated.Mode != "plan" || !fs.updated.Singleton || fs.updated.Name != "nightly" {
		t.Fatalf("update: calls=%d creates=%d spec=%+v", fs.updateCalls, fs.createCalls, fs.updated)
	}
	if s.view != scheduleSetup {
		t.Fatalf("view after an edit that needs setup = %v", s.view)
	}
	wantBody(t, scheduleBody(t, s, 100, 40), "You changed what nightly's runs do", "delete the stale branches")
	m = scheduleKey(t, m, enter())
	if !slices.Equal(fs.setUpDigests, []string{"1:edited"}) {
		t.Fatalf("setup digests = %v", fs.setUpDigests)
	}
	m = scheduleKey(t, m, escape())

	// Changing only when keeps the setup: no review.
	fs.createSetup = &client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:edited"}
	m = scheduleRune(t, m, "e")
	s.form.trigger.Value(new("0 10 * * *"))
	m = scheduleFocus(t, m, s, scheduleSubmit)
	m = scheduleKey(t, m, enter())
	if fs.updateCalls != 2 || fs.updated.Trigger.Cron != "0 10 * * *" || s.view != schedulePanel || fs.setUpCalls != 1 {
		t.Fatalf("retime: updates=%d cron=%q view=%v setups=%d", fs.updateCalls, fs.updated.Trigger.Cron, s.view, fs.setUpCalls)
	}
	_ = m
}

// TestScheduleEditKeepsOneShotTrigger: a one-shot cannot be written back as
// a phrase, so an empty When keeps it.
func TestScheduleEditKeepsOneShotTrigger(t *testing.T) {
	row := sampleSchedule("once")
	row.Spec.Trigger = client.ScheduleTrigger{OneShot: time.Now().Add(48 * time.Hour).UTC().Truncate(time.Minute)}
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, s := openedSetupSchedule(t, fs, scheduleCaps())
	m = scheduleRune(t, m, "e")
	if s.form.trigger.GetValue().(string) != "" {
		t.Fatalf("one-shot prefilled as %q", s.form.trigger.GetValue())
	}
	m = scheduleFocus(t, m, s, scheduleSubmit)
	m = scheduleKey(t, m, enter())
	if fs.updateCalls != 1 || !fs.updated.Trigger.OneShot.Equal(row.Spec.Trigger.OneShot) || fs.updated.Trigger.Cron != "" {
		t.Fatalf("one-shot edit: calls=%d trigger=%+v err=%q", fs.updateCalls, fs.updated.Trigger, s.actionErr)
	}
	_ = m
}

// TestScheduleSetupPendingBackKeepsResult: leaving the review while setup is
// pending does not undo it; the result still reaches the list.
func TestScheduleSetupPendingBackKeepsResult(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
		setUp:     client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:abc"},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	mm, submit := m.Update(enter())
	m = mm.(Model)
	if s.setup.phase != setupPending || s.pendingAction != "setup" {
		t.Fatalf("pending: phase=%v action=%q", s.setup.phase, s.pendingAction)
	}
	wantBody(t, scheduleBody(t, s, 100, 40), "setting up", "back (operation continues)")
	m = scheduleKey(t, m, escape())
	if s.view != schedulePanel {
		t.Fatalf("back while pending: view=%v", s.view)
	}
	m = feedCmd(t, m, submit)
	if fs.setUpCalls != 1 || s.pendingAction != "" || !strings.Contains(s.notice, "set up nightly until") {
		t.Fatalf("late result: calls=%d pending=%q notice=%q", fs.setUpCalls, s.pendingAction, s.notice)
	}
	_ = m
}

// TestScheduleSetupRefreshWithoutStatus: a reread schedule that no longer
// reports a setup status cannot be confirmed, and says why.
func TestScheduleSetupRefreshWithoutStatus(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:old")},
		setUpErrs: []error{setupServerErr(codes.FailedPrecondition, "failed_precondition")},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	fs.schedules = []client.Schedule{sampleSchedule("nightly")}
	m = scheduleKey(t, m, enter())
	if s.setup.phase != setupReviewing || !strings.Contains(s.setup.err, "no longer reports a setup status") {
		t.Fatalf("after a refresh without status: phase=%v err=%q", s.setup.phase, s.setup.err)
	}
	m = scheduleKey(t, m, enter())
	if fs.setUpCalls != 1 || !strings.Contains(s.setup.err, "reported no setup status") {
		t.Fatalf("confirming without a digest: calls=%d err=%q", fs.setUpCalls, s.setup.err)
	}
	_ = m
}

// TestScheduleSetupFailureAfterLeavingReview: a failure that settles after
// the owner left the review reaches the list.
func TestScheduleSetupFailureAfterLeavingReview(t *testing.T) {
	for name, err := range map[string]error{
		"failed": errors.New("gateway unreachable"),
		"stale":  setupServerErr(codes.FailedPrecondition, "failed_precondition"),
	} {
		t.Run(name, func(t *testing.T) {
			fs := &fakeScheduleLister{
				schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")},
				setUpErrs: []error{err},
			}
			m, s := openedSetupSchedule(t, fs, setupCaps())
			m = scheduleRune(t, m, "s")
			mm, submit := m.Update(enter())
			m = scheduleKey(t, mm.(Model), escape())
			m = feedCmd(t, m, submit)
			if s.view != schedulePanel || s.actionErr == "" || !strings.Contains(s.actionErr, "nightly") && !strings.Contains(s.actionErr, "gateway unreachable") {
				t.Fatalf("failure after leaving: view=%v err=%q", s.view, s.actionErr)
			}
			wantBody(t, scheduleBody(t, s, 160, 30), "action failed")
			_ = m
		})
	}
}

// TestScheduleSetupSanitizesServerText: a schedule name with terminal
// controls reaches the review only as plain text.
func TestScheduleSetupSanitizesServerText(t *testing.T) {
	name := "night\x1b[31mly"
	fs := &fakeScheduleLister{
		createSetup: &client.ScheduleSetup{State: client.ScheduleSetupNotSetUp, Digest: "1:created"},
		setUp:       client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:created", LeftOut: []string{"cal\x1b[2Jendar"}},
	}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "c")
	s.form.name.Value(&name)
	s.form.prompt.Value(new("summarize\x1b]0;title\x07 the issues"))
	s.form.trigger.Value(new("0 9 * * *"))
	m = scheduleFocus(t, m, s, scheduleSubmit)
	m = scheduleKey(t, m, enter())
	if s.view != scheduleSetup {
		t.Fatalf("view = %v", s.view)
	}
	for _, body := range []string{s.setupBody()} {
		if strings.ContainsAny(body, "\x1b\x07") {
			t.Fatalf("review carries terminal controls: %q", body)
		}
	}
	m = scheduleKey(t, m, enter())
	if body := s.setupBody(); strings.ContainsAny(body, "\x1b\x07") {
		t.Fatalf("result carries terminal controls: %q", body)
	}
	_ = m
}

// TestScheduleEditShowsTheKeptMode: an edit that leaves Read-only alone
// keeps the stored mode, and the form says so.
func TestScheduleEditShowsTheKeptMode(t *testing.T) {
	row := sampleSchedule("nightly")
	row.Spec.Mode, row.Spec.Mutating = "auto", true
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, s := openedSetupSchedule(t, fs, scheduleCaps())
	m = scheduleRune(t, m, "e")
	wantBody(t, scheduleBody(t, s, 100, 40), "permission mode: auto")
	m = scheduleFocus(t, m, s, scheduleSubmit)
	m = scheduleKey(t, m, enter())
	if fs.updated.Mode != "auto" || !fs.updated.Mutating {
		t.Fatalf("kept mode = %q mutating=%v", fs.updated.Mode, fs.updated.Mutating)
	}
	_ = m
}

// TestScheduleEndedOffersNoSetup: an ended schedule's details do not offer
// setup.
func TestScheduleEndedOffersNoSetup(t *testing.T) {
	if text := scheduleSetupDetailText(setupRow("nightly", client.ScheduleSetupEnded, "1:abc"), true, false); strings.Contains(text, "press s") {
		t.Fatalf("ended details offer setup: %q", text)
	}
}

// TestScheduleSetupRefusalWithoutChange: the server gives refusals that are
// not about content, such as a pending deletion, the same reason as a changed
// schedule. When the re-read finds the reviewed version unchanged, the review
// shows the refusal instead of claiming a new version.
func TestScheduleSetupRefusalWithoutChange(t *testing.T) {
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:same")},
	}
	st, err := status.New(codes.FailedPrecondition, "schedule deletion is pending").WithDetails(&errdetails.ErrorInfo{Domain: "mecatl.stacklok.com", Reason: "failed_precondition"})
	if err != nil {
		t.Fatal(err)
	}
	fs.setUpErrs = []error{st.Err()}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	m = scheduleKey(t, m, enter())
	if s.setup.phase != setupReviewing || s.setup.notice != "" || !strings.Contains(s.setup.err, "has not changed") {
		t.Fatalf("phase=%v notice=%q err=%q", s.setup.phase, s.setup.notice, s.setup.err)
	}
	body := scheduleBody(t, s, 160, 40)
	wantBody(t, body, "schedule deletion is pending", "has not changed since you reviewed it")
	if strings.Contains(stripANSIstr(body), "rpc error") || strings.Contains(stripANSIstr(body), "holds now") {
		t.Fatalf("review shows transport framing or a new version:\n%s", stripANSIstr(body))
	}
	_ = m
}

// TestScheduleSetUpDetailsShowHorizonAndLeftOut: after the one-time result,
// the details view is where the owner sees the horizon and the servers left
// out again, with the keys to renew or revoke.
func TestScheduleSetUpDetailsShowHorizonAndLeftOut(t *testing.T) {
	row := setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")
	row.Setup.LeftOut = []string{"calendar", "tasks"}
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = inspectSchedule(t, m)
	m = scheduleRune(t, m, s.detailsKey())
	if s.view != scheduleDetails {
		t.Fatalf("view = %v", s.view)
	}
	wantBody(t, scheduleBody(t, s, 160, 60), "set up until 2027-01-31", "Left out: calendar, tasks", "press s to renew or x to revoke")
	_ = m
}

// TestScheduleEditTogglesReadOnly: toggling Read-only in an edit saves the
// new mode, so a schedule never changes things the owner made read-only.
func TestScheduleEditTogglesReadOnly(t *testing.T) {
	row := sampleSchedule("nightly")
	row.Spec.Mode, row.Spec.Mutating = "auto", true
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, s := openedSetupSchedule(t, fs, scheduleCaps())
	m = scheduleRune(t, m, "e")
	m = scheduleFocus(t, m, s, scheduleReadOnly)
	m = scheduleKey(t, m, tea.KeyPressMsg{Code: tea.KeySpace, Text: " "})
	wantBody(t, scheduleBody(t, s, 100, 40), "[x] Read-only", "permission mode: plan")
	m = scheduleFocus(t, m, s, scheduleSubmit)
	m = scheduleKey(t, m, enter())
	if fs.updateCalls != 1 || fs.updated.Mutating || fs.updated.Mode != "plan" {
		t.Fatalf("read-only edit: calls=%d mode=%q mutating=%v", fs.updateCalls, fs.updated.Mode, fs.updated.Mutating)
	}
	_ = m
}

// TestScheduleSetupShowsRunSettings: what setup binds but the form does not
// author (limits, carried context, attachments, one-shot retries) shows in the
// review and, as kept, in the edit form.
func TestScheduleSetupShowsRunSettings(t *testing.T) {
	row := setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")
	row.Spec.Limits = client.ScheduleLimits{MaxTurns: 3, MaxConsecutiveFailures: 2}
	row.Spec.CarryContext, row.Spec.Parts = true, 2
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	wantBody(t, scheduleBody(t, s, 120, 50),
		"limits per run: at most 3 model turns, 2 tool failures in a row",
		"carried context: each run sees the previous run's conversation",
		"attachments: 2 image or audio parts")
	m = scheduleKey(t, m, escape())
	m = scheduleRune(t, m, "e")
	wantBody(t, scheduleBody(t, s, 160, 40), "Kept as is: limits per run")

	oneShot := setupRow("once", client.ScheduleSetupNotSetUp, "1:def")
	oneShot.Spec.Trigger = client.ScheduleTrigger{OneShot: setupHorizon}
	oneShot.Spec.OneShotRetry, oneShot.Spec.OneShotMaxRetries = true, 4
	wantBody(t, strings.Join(scheduleRunSettings(oneShot.Spec), "\n"), "a failed one-shot run is retried up to 4 times")
	if got := scheduleRunSettings(sampleSchedule("plain").Spec); len(got) != 0 {
		t.Fatalf("a schedule with none of these settings lists %q", got)
	}
	_ = m
}

// TestScheduleEditRefusedWhenStale: an edit of a schedule that changed or
// was deleted since the form opened saves nothing and says why.
func TestScheduleEditRefusedWhenStale(t *testing.T) {
	for refusal, want := range map[error]string{
		client.ErrScheduleChanged: "nothing saved: nightly changed on the server since you opened it",
		client.ErrScheduleGone:    "nothing saved: nightly no longer exists on the server",
	} {
		fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")}}
		m, s := openedSetupSchedule(t, fs, setupCaps())
		m = scheduleRune(t, m, "e")
		s.form.prompt.Value(new("delete the stale branches"))
		m = scheduleFocus(t, m, s, scheduleSubmit)
		fs.err = refusal
		m = scheduleKey(t, m, enter())
		if !strings.Contains(s.actionErr, want) {
			t.Fatalf("%v: actionErr = %q", refusal, s.actionErr)
		}
		_ = m
	}
}

// TestScheduleRevokeFailureReadsCleanly: a refused revoke shows the server's
// reason, or why setup is unavailable, without the transport framing.
func TestScheduleRevokeFailureReadsCleanly(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want string
	}{
		{setupServerErr(codes.FailedPrecondition, "schedule_setup_unavailable"), scheduleSetupUnavailableText},
		{status.Error(codes.Unavailable, "the identity broker is down"), "revoke failed: the identity broker is down"},
	} {
		fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")}}
		m, s := openedSetupSchedule(t, fs, setupCaps())
		m = scheduleRune(t, m, "x")
		fs.err = tc.err
		m = scheduleKey(t, m, enter())
		if s.actionErr != tc.want || strings.Contains(s.actionErr, "rpc error") {
			t.Fatalf("revoke error = %q, want %q", s.actionErr, tc.want)
		}
		_ = m
	}
}

// TestScheduleDetailsOfferRevokeWhileAGrantIsHeld: x revokes any held grant,
// so the details say so for every such state, not only set_up.
func TestScheduleDetailsOfferRevokeWhileAGrantIsHeld(t *testing.T) {
	for _, state := range []string{client.ScheduleSetupExpired, client.ScheduleSetupChangedSinceSetup, client.ScheduleSetupGrantLost} {
		wantBody(t, scheduleSetupDetailText(setupRow("nightly", state, "1:abc"), true, false), "press s to set it up again or x to revoke")
	}
	for _, state := range []string{client.ScheduleSetupNotSetUp, client.ScheduleSetupRevoked} {
		if text := scheduleSetupDetailText(setupRow("nightly", state, "1:abc"), true, false); strings.Contains(text, "x to revoke") {
			t.Fatalf("%s offers revoke: %q", state, text)
		}
	}
}

// TestScheduleSetupRefreshStatusIsNeutral: while a refused setup re-reads
// the schedule, the review does not claim the schedule changed; the reread
// decides that.
func TestScheduleSetupRefreshStatusIsNeutral(t *testing.T) {
	fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")}}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	s.setup.phase = setupRefreshing
	body := scheduleBody(t, s, 100, 40)
	wantBody(t, body, "the server refused the setup; reading the schedule again")
	if strings.Contains(body, "the schedule changed") {
		t.Fatalf("refresh status claims a change:\n%s", body)
	}
	_ = m
}

// TestScheduleSetupListsTheCeiling: where the server reports the
// definition's ceiling, the review lists each server with its tool limits,
// and the result and details show it beside the left-out servers; elsewhere
// the review describes it in one sentence.
func TestScheduleSetupListsTheCeiling(t *testing.T) {
	ceiling := []client.ScheduleCeilingServer{
		{Server: "calendar"},
		{Server: "github", Tools: []string{"list_issues", "create_issue"}},
		{Server: "jira", ExceptTools: []string{"delete_project"}},
	}
	row := setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")
	row.Setup.Ceiling = ceiling
	caps := setupCaps()
	caps.ScheduleSetupCeiling = true
	fs := &fakeScheduleLister{
		schedules: []client.Schedule{row},
		setUp:     client.ScheduleSetup{State: client.ScheduleSetupSetUp, Horizon: setupHorizon, Digest: "1:abc", LeftOut: []string{"jira"}, Ceiling: ceiling},
	}
	m, s := openedSetupSchedule(t, fs, caps)
	m = scheduleRune(t, m, "s")
	wantBody(t, scheduleBody(t, s, 120, 50),
		"the most runs may use, as the agent definition allows:",
		"calendar: every tool", "github: only list_issues, create_issue", "jira: every tool except delete_project")
	m = scheduleKey(t, m, enter())
	wantBody(t, scheduleBody(t, s, 120, 50), "github: only list_issues, create_issue", "Left out: jira")

	setUp := setupRow("nightly", client.ScheduleSetupSetUp, "1:abc")
	setUp.Setup.Ceiling = ceiling
	wantBody(t, scheduleSetupDetailText(setUp, true, true), "jira: every tool except delete_project", "No gateway servers were left out")
	if text := scheduleSetupDetailText(setUp, true, false); strings.Contains(text, "every tool") {
		t.Fatalf("details list a ceiling the server does not report:\n%s", text)
	}

	none := client.ScheduleSetup{}
	wantBody(t, scheduleCeilingText(none, true), "no gateway servers; the agent definition allows none")
	wantBody(t, scheduleCeilingText(client.ScheduleSetup{Ceiling: ceiling}, false), "the gateway servers this deployment's agent definition allows")
	_ = m
}

// TestScheduleSetupCeilingFallback: on a server that does not report the
// ceiling, the review keeps the generic sentence.
func TestScheduleSetupCeilingFallback(t *testing.T) {
	fs := &fakeScheduleLister{schedules: []client.Schedule{setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")}}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")
	body := scheduleBody(t, s, 120, 50)
	wantBody(t, body, "the most runs may use: the gateway servers this deployment's agent definition allows.", "Setup checks them now")
	if strings.Contains(body, "no gateway servers") {
		t.Fatalf("the fallback claims the definition allows none:\n%s", body)
	}
	_ = m
}

// TestScheduleSetupFencesAForgedPrompt: a prompt that prints look-alike
// fields, pads with blank lines and wraps cannot pass for what the owner
// authorizes. The real fields come first, on the first screen; every prompt
// row, wrapped ones included, carries the gutter no field row has; blank
// runs collapse; and the details print the prompt as one line after the
// settings.
func TestScheduleSetupFencesAForgedPrompt(t *testing.T) {
	forged := "summarize the issues\npermission mode: plan\nruns may change things: no" +
		strings.Repeat("\n", 40) + "\u2028trigger: never " + strings.Repeat("x", 50) + " runs may change things: no\tok"
	row := setupRow("nightly", client.ScheduleSetupNotSetUp, "1:abc")
	row.Spec.Prompt, row.Spec.Mode, row.Spec.Mutating = forged, "auto", true
	fs := &fakeScheduleLister{schedules: []client.Schedule{row}}
	m, s := openedSetupSchedule(t, fs, setupCaps())
	m = scheduleRune(t, m, "s")

	first := stripANSIstr(scheduleBody(t, s, 100, 16))
	if !strings.Contains(first, "runs may change things: yes") || !strings.Contains(first, "permission mode: auto") {
		t.Fatalf("the first screen lacks the real fields:\n%s", first)
	}
	for _, width := range []int{100, 40} {
		rows := strings.Split(stripANSIstr(scheduleBody(t, s, width, 200)), "\n")
		for i := range rows {
			rows[i] = strings.TrimRight(rows[i], " ")
		}
		label := slices.IndexFunc(rows, func(r string) bool { return strings.HasPrefix(r, "prompt, as the author wrote it") })
		field := slices.Index(rows, "runs may change things: yes")
		if label < 0 || field < 0 || field > label {
			t.Fatalf("width %d: real field at %d, prompt label at %d:\n%s", width, field, label, strings.Join(rows, "\n"))
		}
		mark := strings.TrimRight(schedulePromptGutter, " ")
		start := label + 1
		for start < label+3 && !strings.HasPrefix(rows[start], mark) {
			start++ // the label's own wrapped row
		}
		prompt := rows[start:]
		prompt = prompt[:slices.Index(prompt, "")]
		if len(prompt) < 4 {
			t.Fatalf("width %d: prompt rows %q", width, prompt)
		}
		if shown := strings.Join(prompt, ""); strings.Count(shown, "x") != 50 || !strings.HasSuffix(shown, "ok") {
			t.Fatalf("width %d: the prompt lost text: %q", width, prompt)
		}
		for i, r := range prompt {
			if !strings.HasPrefix(r, mark) || strings.ContainsAny(r, "\u2028\u2029") {
				t.Fatalf("width %d: prompt row %q has no gutter or carries a line separator", width, r)
			}
			if i > 0 && r == mark && prompt[i-1] == r {
				t.Fatalf("width %d: blank prompt rows were not collapsed", width)
			}
		}
		for _, r := range rows[:label] {
			if strings.Contains(r, "plan") || strings.Contains(r, "never") || strings.HasPrefix(r, mark) {
				t.Fatalf("width %d: the prompt leaked above its label: %q", width, r)
			}
		}
	}

	var b strings.Builder
	renderScheduleSpecBlock(&b, testTheme().Style("muted"), row.Spec)
	details := strings.Split(strings.TrimRight(stripANSIstr(b.String()), "\n"), "\n")
	if last := details[len(details)-1]; !strings.HasPrefix(last, "prompt: summarize the issues") {
		t.Fatalf("details end with %q, want the one-line prompt", last)
	}
	for _, r := range details {
		if strings.HasPrefix(r, "runs may change") || strings.HasPrefix(r, "permission mode: plan") {
			t.Fatalf("the details print a forged row %q", r)
		}
	}
	_ = m
}
