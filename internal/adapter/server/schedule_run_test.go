package server_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/server"
	"github.com/stacklok/mecatl/internal/identitybroker"
)

// grantingBroker is the recording broker answering a scheduled run's open
// as the broker does for a schedule holding a stored grant: the run's
// session lists the grant's tools. Its owner is the one granted reports,
// the owner the broker recorded with the grant, when set.
type grantingBroker struct {
	*recordingBroker
	granted identitybroker.Owner
	// tools, when set, is the grant's tool list in place of calendar's echo.
	tools *identitybroker.ToolList
}

func (b grantingBroker) grant(s identitybroker.Session) identitybroker.Session {
	if s.ScheduleID == "" {
		return s
	}
	tools := identitybroker.NewToolList(identitybroker.ToolListServer{Server: "calendar", Tools: []string{"echo"}})
	s.Tools = &tools
	if b.tools != nil {
		s.Tools = b.tools
	}
	if b.granted != (identitybroker.Owner{}) {
		s.Owner = b.granted
	}
	return s
}

func (b grantingBroker) OpenSession(ctx context.Context, req identitybroker.OpenSessionRequest) (identitybroker.Session, error) {
	s, err := b.recordingBroker.OpenSession(ctx, req)
	return b.grant(s), err
}

func (b grantingBroker) FindSession(ctx context.Context, req identitybroker.FindSessionRequest) (identitybroker.Session, bool, error) {
	s, ok, err := b.recordingBroker.FindSession(ctx, req)
	return b.grant(s), ok, err
}

// setUpNightly is nightly as the store records it once its owner set it up.
func setUpNightly(t *testing.T) port.Schedule {
	t.Helper()
	sched := nightly
	sched.Spec.Setup = port.ScheduleSetup{DigestVersion: server.ScheduleDigestVersion, Digest: "recorded-at-setup"}
	return sched
}

// TestScheduledRunOpensFromItsSchedule pins that each run, timer or manual,
// opens its broker session naming its schedule's broker ID and its digest as
// the run fires it, with what started it and no token, that the open is
// the same for both, and that a run of a schedule never set up runs without
// a grant, under the schedule's owner, and says so.
func TestScheduledRunOpensFromItsSchedule(t *testing.T) {
	var opens []identitybroker.OpenSessionRequest
	for _, tc := range []struct {
		id      session.SessionID
		manual  bool
		trigger identitybroker.ScheduleTrigger
	}{
		{id: "fire-timer", trigger: identitybroker.ScheduleTriggerTimer},
		{id: "fire-manual", manual: true, trigger: identitybroker.ScheduleTriggerManual},
	} {
		broker := newRecordingBroker()
		svc := newScheduleGrantService(t, broker, mockllm.New(mockllm.TextTurn("done")))
		run := beginScheduledRun(t, svc, tc.id, nightly, tc.manual)
		if got := run.Authority(); got != "" {
			t.Fatalf("authority before the open = %q, want none", got)
		}
		sess := createScheduledSession(t.Context(), t, svc, tc.id)
		if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
			t.Fatalf("%s run: %v", tc.trigger, err)
		}
		reqs := broker.openRequests()
		if len(reqs) != 1 {
			t.Fatalf("%s run opened %d times, want once at its entry", tc.trigger, len(reqs))
		}
		req := reqs[0]
		if req.Trigger != tc.trigger || req.HostSessionID != string(tc.id) || !req.AccessToken.IsZero() {
			t.Fatalf("%s run's open = %+v, want its host session, its trigger, and no token", tc.trigger, req)
		}
		req.HostSessionID, req.Incarnation, req.Trigger = "", "", ""
		opens = append(opens, req)
		if got := run.Authority(); got != port.FireAuthorityNoGrant {
			t.Fatalf("%s run's authority = %q, want %q", tc.trigger, got, port.FireAuthorityNoGrant)
		}
		saved, err := svc.GetSession(t.Context(), sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if owner := saved.RunOwner(); owner == nil || owner.Issuer != brokerAlice.Issuer || owner.Subject != brokerAlice.Subject {
			t.Fatalf("%s run's owner = %+v, want the schedule's owner", tc.trigger, owner)
		}
	}
	if opens[0] != opens[1] || !strings.HasPrefix(opens[0].ScheduleID, "sch_") || opens[0].Digest.Version != server.ScheduleDigestVersion || opens[0].Digest.Value == "" {
		t.Fatalf("opens = %+v, want both naming the schedule's broker ID and digest", opens)
	}

	// An edit to what the run does changes the digest it carries; an edit to
	// its trigger does not.
	digestOf := func(sched port.Schedule) identitybroker.ScheduleDigest {
		t.Helper()
		broker := newRecordingBroker()
		svc := newScheduleGrantService(t, broker, mockllm.New(mockllm.TextTurn("done")))
		beginScheduledRun(t, svc, "fire-digest", sched, false)
		sess := createScheduledSession(t.Context(), t, svc, "fire-digest")
		if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
			t.Fatal(err)
		}
		return broker.openRequests()[0].Digest
	}
	retimed, edited := nightly, nightly
	retimed.Spec.Trigger = port.TriggerSpec{Cron: "0 4 * * *"}
	edited.Spec.Prompt = "close the stale issues"
	if digestOf(retimed) != opens[0].Digest || digestOf(edited) == opens[0].Digest {
		t.Fatal("the run's digest follows the trigger or ignores the prompt")
	}
}

// TestScheduledRunActsOnItsGrant pins that a run opened from its schedule's
// grant reports so and runs under its schedule's owner, the owner the broker
// checked against the grant's, and that a run whose broker session opens for
// another owner does not start: a pairing bug, never another identity.
func TestScheduledRunActsOnItsGrant(t *testing.T) {
	t.Run("the schedule's owner", func(t *testing.T) {
		svc := newScheduleGrantService(t, grantingBroker{recordingBroker: newRecordingBroker()}, mockllm.New(mockllm.TextTurn("done")))
		run := beginScheduledRun(t, svc, "fire-granted", setUpNightly(t), false)
		sess := createScheduledSession(t.Context(), t, svc, "fire-granted")
		if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
			t.Fatal(err)
		}
		if got := run.Authority(); got != port.FireAuthorityScheduleGrant {
			t.Fatalf("authority = %q, want %q", got, port.FireAuthorityScheduleGrant)
		}
		saved, err := svc.GetSession(t.Context(), sess.ID)
		if err != nil {
			t.Fatal(err)
		}
		if owner := saved.RunOwner(); owner == nil || owner.Issuer != brokerAlice.Issuer || owner.Subject != brokerAlice.Subject {
			t.Fatalf("run owner = %+v, want the schedule's owner %+v", owner, brokerAlice)
		}
	})
	t.Run("another owner", func(t *testing.T) {
		other := identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: "mallory-1"}
		llm := mockllm.New(mockllm.TextTurn("must not run"))
		svc := newScheduleGrantService(t, grantingBroker{recordingBroker: newRecordingBroker(), granted: other}, llm)
		run := beginScheduledRun(t, svc, "fire-other-owner", setUpNightly(t), false)
		sess := createScheduledSession(t.Context(), t, svc, "fire-other-owner")
		if err := runScheduled(t.Context(), svc, sess.ID); !errors.Is(err, server.ErrIdentityBrokerSessionRefused) {
			t.Fatalf("run = %v, want %v", err, server.ErrIdentityBrokerSessionRefused)
		}
		if run.Authority() != "" || llm.Calls() != 0 {
			t.Fatalf("authority %q, model turns %d; want neither", run.Authority(), llm.Calls())
		}
	})
}

// TestScheduledRunFailsClosed pins that a run whose open the broker
// refuses, or that lost its grant, does not start, reaching the model never,
// and ends with the design's outcome: "needs owner action" for a schedule
// that needs setup again or whose owner's sign-in was revoked, "schedule
// ended" for a deleted one, and the infrastructure or pairing failure
// otherwise, with no authority.
func TestScheduledRunFailsClosed(t *testing.T) {
	refused := func(reason identitybroker.Reason, code identitybroker.Code) func(*recordingBroker) {
		return func(b *recordingBroker) { b.openErr = identitybroker.NewError(code, reason, "refused") }
	}
	for name, tc := range map[string]struct {
		sched     func(*testing.T) port.Schedule
		refuse    func(*recordingBroker)
		want      error
		authority port.FireAuthority
	}{
		"changed since setup, past its horizon, or revoked": {
			refuse: refused(identitybroker.ReasonSetupRequired, identitybroker.CodeFailedPrecondition),
			want:   server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
		"owner signed out": {
			refuse: refused(identitybroker.ReasonSignedOut, identitybroker.CodeFailedPrecondition),
			want:   server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
		"owner must sign in again": {
			refuse: refused(identitybroker.ReasonOwnerActionRequired, identitybroker.CodeFailedPrecondition),
			want:   server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
		"deleted": {
			refuse: refused(identitybroker.ReasonScheduleEnded, identitybroker.CodeFailedPrecondition),
			want:   server.ErrScheduleEnded, authority: port.FireAuthorityScheduleEnded,
		},
		"another owner": {
			refuse: refused(identitybroker.ReasonOwnerMismatch, identitybroker.CodePermissionDenied),
			want:   server.ErrIdentityBrokerSessionRefused,
		},
		"open record not accepted": {
			refuse:    refused(identitybroker.ReasonRecordNotAccepted, identitybroker.CodeUnavailable),
			want:      server.ErrIdentityBrokerUnavailable,
			authority: port.FireAuthorityOpenNotRecorded,
		},
		"set up, but the broker lost the grant": {
			sched: setUpNightly, want: server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
		"revoked, and the broker lost the revocation": {
			sched: func(*testing.T) port.Schedule {
				sched := nightly
				sched.Spec.Setup = port.ScheduleSetup{Revoked: true}
				return sched
			},
			want: server.ErrScheduleNeedsOwnerAction, authority: port.FireAuthorityNeedsOwnerAction,
		},
	} {
		t.Run(name, func(t *testing.T) {
			broker := newRecordingBroker()
			llm := mockllm.New(mockllm.TextTurn("must not run"))
			svc := newScheduleGrantService(t, broker, llm)
			sched := nightly
			if tc.sched != nil {
				sched = tc.sched(t)
			}
			run := beginScheduledRun(t, svc, "fire-refused", sched, false)
			sess := createScheduledSession(t.Context(), t, svc, "fire-refused")
			if tc.refuse != nil {
				broker.set(tc.refuse)
			}
			err := runScheduled(t.Context(), svc, sess.ID)
			if !errors.Is(err, tc.want) {
				t.Fatalf("run = %v, want %v", err, tc.want)
			}
			if got := run.Authority(); got != tc.authority {
				t.Fatalf("authority = %q, want %q", got, tc.authority)
			}
			if n := llm.Calls(); n != 0 {
				t.Fatalf("the model ran %d turns of a refused run", n)
			}
		})
	}
	if !errors.Is(server.ErrScheduleNeedsOwnerAction, server.ErrFailedPrecondition) || !errors.Is(server.ErrScheduleEnded, port.ErrScheduleNotFound) {
		t.Fatal("a manual fire's refusal does not map to FailedPrecondition or NotFound")
	}
}

// TestScheduledSessionWithoutARunDoesNotOpen pins that a scheduled session
// whose run the fire did not begin never opens a broker session, which
// would act without its schedule's checks.
func TestScheduledSessionWithoutARunDoesNotOpen(t *testing.T) {
	broker := newRecordingBroker()
	llm := mockllm.New(mockllm.TextTurn("must not run"))
	svc := newScheduleGrantService(t, broker, llm)
	sess := createScheduledSession(t.Context(), t, svc, "fire-untracked")
	if err := runScheduled(t.Context(), svc, sess.ID); !errors.Is(err, server.ErrFailedPrecondition) {
		t.Fatalf("run = %v, want %v", err, server.ErrFailedPrecondition)
	}
	if n := broker.openCount(); n != 0 || llm.Calls() != 0 {
		t.Fatalf("opens = %d, model turns = %d; want neither", n, llm.Calls())
	}
}

// TestScheduledRunOfAnUnknownDigestVersion pins that a schedule set up under
// a digest version this build cannot compute does not run: it needs setup
// again.
func TestScheduledRunOfAnUnknownDigestVersion(t *testing.T) {
	svc := newScheduleGrantService(t, newRecordingBroker(), mockllm.New())
	sched := nightly
	sched.Spec.Setup = port.ScheduleSetup{DigestVersion: "99", Digest: "recorded-at-setup"}
	run, err := svc.BeginScheduledRun("fire-unknown-version", sched, false)
	if !errors.Is(err, server.ErrScheduleNeedsOwnerAction) || run == nil || run.Authority() != port.FireAuthorityNeedsOwnerAction {
		t.Fatalf("BeginScheduledRun = %+v, %v; want needs owner action", run, err)
	}
}

// TestScheduledRunWithoutTheIdentityBroker pins that a fire on a deployment
// without the identity broker tracks nothing and reports no authority.
// newScheduleGrantService is newIdentityBrokerService on a deployment that
// can issue schedule grants, where scheduled runs open from their schedule.
func newScheduleGrantService(t *testing.T, broker identitybroker.Service, llm *mockllm.Provider, configure ...func(*server.Config)) *server.Service {
	t.Helper()
	return newIdentityBrokerService(t, broker, llm, append([]func(*server.Config){func(cfg *server.Config) { cfg.ScheduleSetup.Enabled = true }}, configure...)...)
}

// TestScheduledRunWhereScheduleGrantsAreOff pins a deployment with an
// identity broker that cannot issue schedule grants: its scheduled runs open
// as before schedule grants, under the schedule's owner and naming no
// schedule, even one the store records as set up.
func TestScheduledRunWhereScheduleGrantsAreOff(t *testing.T) {
	broker := newRecordingBroker()
	svc := newIdentityBrokerService(t, broker, mockllm.New(mockllm.TextTurn("done")))
	run := beginScheduledRun(t, svc, "fire-grants-off", setUpNightly(t), false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-grants-off")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	reqs := broker.openRequests()
	if len(reqs) != 1 || reqs[0].ScheduleID != "" || reqs[0].Trigger != "" || reqs[0].Owner != (identitybroker.Owner{Issuer: brokerAlice.Issuer, Subject: brokerAlice.Subject}) {
		t.Fatalf("opens = %+v, want one as the schedule's owner naming no schedule", reqs)
	}
	if got := run.Authority(); got != "" {
		t.Fatalf("authority = %q, want none", got)
	}
}

func TestScheduledRunWithoutTheIdentityBroker(t *testing.T) {
	svc := newIdentityBrokerService(t, nil, mockllm.New(mockllm.TextTurn("done")), func(cfg *server.Config) { cfg.IdentityBroker = nil })
	run := beginScheduledRun(t, svc, "fire-no-broker", nightly, false)
	sess := createScheduledSession(t.Context(), t, svc, "fire-no-broker")
	if err := runScheduled(t.Context(), svc, sess.ID); err != nil {
		t.Fatal(err)
	}
	if got := run.Authority(); got != "" {
		t.Fatalf("authority = %q, want none", got)
	}
}
