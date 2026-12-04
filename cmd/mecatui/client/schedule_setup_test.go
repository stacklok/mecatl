package client

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

// setupScheduleClient scripts the setup RPCs.
type setupScheduleClient struct {
	mecatlv1.ScheduleServiceClient
	setUp       *mecatlv1.SetUpScheduleResponse
	setUpName   string
	setUpDigest string
	revokeName  string
}

func (f *setupScheduleClient) SetUpSchedule(_ context.Context, in *mecatlv1.SetUpScheduleRequest, _ ...grpc.CallOption) (*mecatlv1.SetUpScheduleResponse, error) {
	f.setUpName = in.GetName()
	f.setUpDigest = in.GetExpectedDigest()
	return f.setUp, nil
}

func (f *setupScheduleClient) RevokeScheduleGrant(_ context.Context, in *mecatlv1.RevokeScheduleGrantRequest, _ ...grpc.CallOption) (*mecatlv1.RevokeScheduleGrantResponse, error) {
	f.revokeName = in.GetName()
	return &mecatlv1.RevokeScheduleGrantResponse{}, nil
}

// TestScheduleSetupWrappers: the setup and revoke wrappers name the schedule
// and map the setup status, and a schedule read maps its status, absent when
// the server reports none.
func TestScheduleSetupWrappers(t *testing.T) {
	horizon := time.Date(2026, 12, 31, 0, 0, 0, 0, time.UTC)
	fake := &setupScheduleClient{setUp: &mecatlv1.SetUpScheduleResponse{
		Setup:   &mecatlv1.ScheduleSetupStatus{State: "set_up", Horizon: timestamppb.New(horizon), LeftOut: []string{"jira"}, Digest: "1:abc"},
		Renewal: true,
	}}
	c := &Client{scheduleSvc: fake}
	setup, renewal, err := c.SetUpSchedule(context.Background(), "nightly", "1:abc")
	if err != nil || fake.setUpName != "nightly" || !renewal || setup.State != "set_up" || !setup.Horizon.Equal(horizon) || !slices.Equal(setup.LeftOut, []string{"jira"}) || setup.Digest != "1:abc" || fake.setUpDigest != "1:abc" {
		t.Fatalf("SetUpSchedule = %+v, %v, %v (sent %q)", setup, renewal, err, fake.setUpName)
	}
	if err := c.RevokeScheduleGrant(context.Background(), "nightly"); err != nil || fake.revokeName != "nightly" {
		t.Fatalf("RevokeScheduleGrant = %v (sent %q)", err, fake.revokeName)
	}
	if s := mapSchedule(&mecatlv1.Schedule{Setup: &mecatlv1.ScheduleSetupStatus{State: "not_set_up"}}); s.Setup == nil || s.Setup.State != "not_set_up" || !s.Setup.Horizon.IsZero() {
		t.Fatalf("mapped setup = %+v", s.Setup)
	}
	if s := mapSchedule(&mecatlv1.Schedule{}); s.Setup != nil {
		t.Fatalf("mapped setup of a schedule with none = %+v, want nil", s.Setup)
	}
}

// scheduleBearerServer is a ScheduleService fake; the bearer each request
// carries is recorded by the bearerServer authenticator in front of it.
type scheduleBearerServer struct {
	mecatlv1.UnimplementedScheduleServiceServer
}

func (*scheduleBearerServer) SetUpSchedule(context.Context, *mecatlv1.SetUpScheduleRequest) (*mecatlv1.SetUpScheduleResponse, error) {
	return &mecatlv1.SetUpScheduleResponse{Setup: &mecatlv1.ScheduleSetupStatus{State: "set_up"}}, nil
}

func (*scheduleBearerServer) RevokeScheduleGrant(context.Context, *mecatlv1.RevokeScheduleGrantRequest) (*mecatlv1.RevokeScheduleGrantResponse, error) {
	return &mecatlv1.RevokeScheduleGrantResponse{}, nil
}

func dialScheduleBearerServer(t *testing.T, fake *bearerServer, source TokenSource) *Client {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := grpc.NewServer(grpc.UnaryInterceptor(func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if err := fake.authenticate(ctx, info.FullMethod); err != nil {
			return nil, err
		}
		return handler(ctx, req)
	}))
	mecatlv1.RegisterScheduleServiceServer(srv, &scheduleBearerServer{})
	go func() { _ = srv.Serve(lis) }()
	t.Cleanup(srv.Stop)
	c, err := NewClient(DialConfig{Server: lis.Addr().String(), TokenSource: source})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	return c
}

// staticBearerSource is a TokenSource that cannot refresh.
type staticBearerSource string

func (s staticBearerSource) Token(context.Context) (string, error) { return string(s), nil }

// TestSetUpScheduleSendsARefreshedToken: setup spends its token, so a client
// that can refresh sends the refreshed token on its first attempt, while
// revoke sends the cached one and a source that cannot refresh is used as is.
func TestSetUpScheduleSendsARefreshedToken(t *testing.T) {
	ctx := t.Context()

	fake := &bearerServer{}
	source := &refreshingSource{}
	c := dialScheduleBearerServer(t, fake, source)
	if _, _, err := c.SetUpSchedule(ctx, "nightly", "1:abc"); err != nil {
		t.Fatal(err)
	}
	if got := fake.tokensFor("SetUpSchedule"); !slices.Equal(got, []string{"tok-1"}) {
		t.Fatalf("SetUpSchedule bearers = %v, want exactly the refreshed [tok-1]", got)
	}
	if err := c.RevokeScheduleGrant(ctx, "nightly"); err != nil {
		t.Fatal(err)
	}
	if got := fake.tokensFor("RevokeScheduleGrant"); !slices.Equal(got, []string{"tok-1"}) {
		t.Fatalf("RevokeScheduleGrant bearers = %v, want the cached [tok-1]", got)
	}
	if got := source.count(); got != 1 {
		t.Fatalf("refreshes = %d, want 1 (setup only)", got)
	}

	staticFake := &bearerServer{}
	sc := dialScheduleBearerServer(t, staticFake, staticBearerSource("static-tok"))
	if _, _, err := sc.SetUpSchedule(ctx, "nightly", "1:abc"); err != nil {
		t.Fatal(err)
	}
	if got := staticFake.tokensFor("SetUpSchedule"); !slices.Equal(got, []string{"static-tok"}) {
		t.Fatalf("static SetUpSchedule bearers = %v, want [static-tok]", got)
	}
}

// updateScheduleClient records the UpdateSchedule request.
type updateScheduleClient struct {
	mecatlv1.ScheduleServiceClient
	last *mecatlv1.UpdateScheduleRequest
	err  error
}

func (f *updateScheduleClient) UpdateSchedule(_ context.Context, in *mecatlv1.UpdateScheduleRequest, _ ...grpc.CallOption) (*mecatlv1.UpdateScheduleResponse, error) {
	f.last = in
	if f.err != nil {
		return nil, f.err
	}
	return &mecatlv1.UpdateScheduleResponse{Schedule: &mecatlv1.Schedule{
		Spec:  in.GetSpec(),
		Setup: &mecatlv1.ScheduleSetupStatus{State: ScheduleSetupChangedSinceSetup, Digest: "1:new"},
	}}, nil
}

// TestUpdateScheduleSendsTheWholeSpec: an edit sends every field it keeps, not
// only the ones the form authors, and maps the setup status it returns.
func TestUpdateScheduleSendsTheWholeSpec(t *testing.T) {
	fake := &updateScheduleClient{}
	spec := ScheduleSpec{Name: "nightly", Prompt: "new", Trigger: ScheduleTrigger{Cron: "0 9 * * *"}, Timezone: "Europe/Sofia", Mode: "plan", Mutating: true, Profile: "no-fs", MaxFires: 3, Misfire: "skip", Singleton: true, FireTimeout: time.Minute,
		Limits: ScheduleLimits{MaxToolCalls: 5}, CarryContext: true}
	got, err := (&Client{scheduleSvc: fake}).UpdateSchedule(t.Context(), spec)
	if err != nil {
		t.Fatal(err)
	}
	sent := fake.last.GetSpec()
	if sent.GetName() != "nightly" || sent.GetPrompt() != "new" || sent.GetTrigger().GetCron() != "0 9 * * *" || sent.GetTimezone() != "Europe/Sofia" ||
		sent.GetMode() != mecatlv1.PermissionMode_PERMISSION_MODE_PLAN || !sent.GetMutating() ||
		sent.GetProfile() != "no-fs" || sent.GetMaxFires() != 3 || sent.GetMisfire() != mecatlv1.MisfirePolicy_MISFIRE_SKIP || !sent.GetSingleton() || sent.GetFireTimeout().AsDuration() != time.Minute ||
		sent.GetLimits().GetMaxToolCalls() != 5 || !sent.GetCarryContext() {
		t.Fatalf("sent spec = %+v", sent)
	}
	if got.Setup == nil || got.Setup.State != ScheduleSetupChangedSinceSetup || got.Setup.Digest != "1:new" {
		t.Fatalf("updated setup = %+v", got.Setup)
	}
}

// TestUpdateScheduleKeepsUnmodelledFields: editing a schedule read from the
// server keeps what the form does not author. Limits, content parts and
// carried context are part of what setup binds, so an edit must not reset
// them behind the setup review; a one-shot keeps its retries.
func TestUpdateScheduleKeepsUnmodelledFields(t *testing.T) {
	read := mapScheduleSpec(&mecatlv1.ScheduleSpec{
		Name: "nightly", Prompt: "old", Trigger: &mecatlv1.TriggerSpec{OneShot: timestamppb.New(time.Unix(1_900_000_000, 0))},
		Parts:  []*mecatlv1.Content{{Kind: mecatlv1.Content_KIND_IMAGE, MimeType: "image/png", Url: "https://example.com/a.png"}},
		Limits: &mecatlv1.Limits{MaxTurns: 3, MaxToolCalls: 7}, CarryContext: true, OneShotRetry: true, OneShotMaxRetries: 2,
		Owner: &mecatlv1.Principal{Subject: "alice"}, FireTimeout: durationpb.New(time.Hour),
	})
	if read.Parts != 1 || read.Limits != (ScheduleLimits{MaxTurns: 3, MaxToolCalls: 7}) || !read.CarryContext || !read.OneShotRetry || read.OneShotMaxRetries != 2 {
		t.Fatalf("read spec = %+v", read)
	}
	later := time.Unix(1_900_086_400, 0)
	read.Prompt, read.Trigger, read.FireTimeout = "new", ScheduleTrigger{OneShot: later}, 0
	fake := &updateScheduleClient{}
	if _, err := (&Client{scheduleSvc: fake}).UpdateSchedule(t.Context(), read); err != nil {
		t.Fatal(err)
	}
	sent := fake.last.GetSpec()
	if sent.GetPrompt() != "new" || !sent.GetTrigger().GetOneShot().AsTime().Equal(later) || sent.GetFireTimeout() != nil {
		t.Fatalf("edited fields not applied: %+v", sent)
	}
	if len(sent.GetParts()) != 1 || sent.GetLimits().GetMaxTurns() != 3 || sent.GetLimits().GetMaxToolCalls() != 7 ||
		!sent.GetCarryContext() || !sent.GetOneShotRetry() || sent.GetOneShotMaxRetries() != 2 {
		t.Fatalf("kept fields lost: %+v", sent)
	}
	if sent.GetOwner() != nil {
		t.Fatalf("the client sent an owner: %+v", sent.GetOwner())
	}
}

// TestUpdateScheduleToCronDropsOneShotRetry: the server rejects one-shot
// retries on a cron trigger, and the form cannot change them, so turning a
// one-shot into a cron schedule drops them instead of failing every save.
func TestUpdateScheduleToCronDropsOneShotRetry(t *testing.T) {
	read := mapScheduleSpec(&mecatlv1.ScheduleSpec{
		Name: "nightly", Prompt: "p", Trigger: &mecatlv1.TriggerSpec{OneShot: timestamppb.New(time.Unix(1_900_000_000, 0))},
		CarryContext: true, OneShotRetry: true, OneShotMaxRetries: 2,
	})
	read.Trigger = ScheduleTrigger{Cron: "0 9 * * *"}
	fake := &updateScheduleClient{}
	if _, err := (&Client{scheduleSvc: fake}).UpdateSchedule(t.Context(), read); err != nil {
		t.Fatal(err)
	}
	sent := fake.last.GetSpec()
	if sent.GetTrigger().GetCron() != "0 9 * * *" || sent.GetOneShotRetry() || sent.GetOneShotMaxRetries() != 0 || !sent.GetCarryContext() {
		t.Fatalf("sent spec = %+v", sent)
	}
}

// guardScheduleLister serves one stored version and records updates.
type guardScheduleLister struct {
	stubScheduleLister
	current *Schedule
	getErr  error
	updated *int
}

func (g guardScheduleLister) GetSchedule(context.Context, string) (Schedule, error) {
	if g.getErr != nil {
		return Schedule{}, g.getErr
	}
	return *g.current, nil
}

func (g guardScheduleLister) UpdateSchedule(_ context.Context, spec ScheduleSpec) (Schedule, error) {
	*g.updated++
	return Schedule{Spec: spec}, nil
}

// TestUpdateScheduleCmdRefusesAStaleEdit: an edit is saved only while the
// server still holds the version the form opened; a changed or deleted
// schedule is refused without sending the update.
func TestUpdateScheduleCmdRefusesAStaleEdit(t *testing.T) {
	stored := &mecatlv1.ScheduleSpec{Name: "nightly", Prompt: "old", Trigger: &mecatlv1.TriggerSpec{Cron: "0 9 * * *"}, Limits: &mecatlv1.Limits{MaxTurns: 3}}
	changed := proto.Clone(stored).(*mecatlv1.ScheduleSpec)
	changed.Limits.MaxTurns = 9
	opened := mapScheduleSpec(stored)
	edit := opened
	edit.Prompt = "new"
	for _, tc := range []struct {
		name    string
		current *mecatlv1.ScheduleSpec
		getErr  error
		spec    ScheduleSpec
		want    error
		updates int
	}{
		{"unchanged", stored, nil, edit, nil, 1},
		{"changed since read", changed, nil, edit, ErrScheduleChanged, 0},
		{"deleted since read", nil, status.Error(codes.NotFound, "gone"), edit, ErrScheduleGone, 0},
		{"read fails", nil, status.Error(codes.Unavailable, "down"), edit, nil, 0},
		{"built locally", changed, nil, ScheduleSpec{Name: "nightly", Prompt: "new"}, nil, 1},
	} {
		updates := 0
		current := mapSchedule(&mecatlv1.Schedule{Spec: tc.current})
		lister := guardScheduleLister{current: &current, getErr: tc.getErr, updated: &updates}
		msg, _ := UpdateScheduleCmd(t.Context(), lister, tc.spec, false)().(ScheduleMsg)
		switch {
		case tc.want != nil && !errors.Is(msg.Err, tc.want):
			t.Errorf("%s: err = %v, want %v", tc.name, msg.Err, tc.want)
		case tc.want == nil && tc.getErr != nil && msg.Err == nil:
			t.Errorf("%s: a failed read saved anyway", tc.name)
		case tc.want == nil && tc.getErr == nil && msg.Err != nil:
			t.Errorf("%s: err = %v", tc.name, msg.Err)
		}
		if updates != tc.updates {
			t.Errorf("%s: %d updates sent, want %d", tc.name, updates, tc.updates)
		}
	}
}

// TestUpdateScheduleCmdLeavesTheCheckToAServerThatMakesIt: where the server
// checks the version itself, the edit is sent without reading the schedule
// first.
func TestUpdateScheduleCmdLeavesTheCheckToAServerThatMakesIt(t *testing.T) {
	stored := &mecatlv1.ScheduleSpec{Name: "nightly", Prompt: "old", Trigger: &mecatlv1.TriggerSpec{Cron: "0 9 * * *"}}
	changed := proto.Clone(stored).(*mecatlv1.ScheduleSpec)
	changed.Prompt = "someone else's"
	current := mapSchedule(&mecatlv1.Schedule{Spec: changed})
	updates := 0
	lister := guardScheduleLister{current: &current, getErr: errors.New("must not be read"), updated: &updates}
	msg, _ := UpdateScheduleCmd(t.Context(), lister, mapScheduleSpec(stored), true)().(ScheduleMsg)
	if msg.Err != nil || updates != 1 {
		t.Fatalf("server-checked edit: err=%v updates=%d", msg.Err, updates)
	}
}

// TestUpdateScheduleSendsTheReadVersion: an edit carries the version it was
// read at, and the server's refusals map to the stale-edit errors.
func TestUpdateScheduleSendsTheReadVersion(t *testing.T) {
	read := mapSchedule(&mecatlv1.Schedule{Spec: &mecatlv1.ScheduleSpec{Name: "nightly", Prompt: "p", Trigger: &mecatlv1.TriggerSpec{Cron: "0 9 * * *"}}, Version: "1:read"})
	fake := &updateScheduleClient{}
	c := &Client{scheduleSvc: fake}
	if _, err := c.UpdateSchedule(t.Context(), read.Spec); err != nil || fake.last.GetExpectedVersion() != "1:read" {
		t.Fatalf("sent expected_version %q, err %v", fake.last.GetExpectedVersion(), err)
	}
	for _, tc := range []struct {
		err  error
		want error
	}{
		{serverStatus(t, codes.FailedPrecondition, "schedule_changed"), ErrScheduleChanged},
		{serverStatus(t, codes.NotFound, "schedule_not_found"), ErrScheduleGone},
	} {
		fake.err = tc.err
		if _, err := c.UpdateSchedule(t.Context(), read.Spec); !errors.Is(err, tc.want) {
			t.Errorf("refusal %v mapped to %v, want %v", tc.err, err, tc.want)
		}
	}
	fake.err = serverStatus(t, codes.FailedPrecondition, "failed_precondition")
	if _, err := c.UpdateSchedule(t.Context(), read.Spec); errors.Is(err, ErrScheduleChanged) {
		t.Error("another precondition refusal read as a changed schedule")
	}
	fake.err = serverStatus(t, codes.NotFound, "schedule_not_found")
	if _, err := c.UpdateSchedule(t.Context(), ScheduleSpec{Name: "nightly", Prompt: "p"}); errors.Is(err, ErrScheduleGone) {
		t.Error("an update with no read version read a missing schedule as deleted since it was read")
	}
}

// TestScheduleSetupMapsTheCeiling: a setup status maps the definition's
// ceiling, each server with its tool limits.
func TestScheduleSetupMapsTheCeiling(t *testing.T) {
	got := mapScheduleSetup(&mecatlv1.ScheduleSetupStatus{State: "set_up", Ceiling: []*mecatlv1.ScheduleCeilingServer{
		{Server: "github", Tools: []string{"list_issues"}}, {Server: "jira", ExceptTools: []string{"delete_project"}},
	}})
	want := []ScheduleCeilingServer{{Server: "github", Tools: []string{"list_issues"}}, {Server: "jira", ExceptTools: []string{"delete_project"}}}
	if !slices.EqualFunc(got.Ceiling, want, func(a, b ScheduleCeilingServer) bool {
		return a.Server == b.Server && slices.Equal(a.Tools, b.Tools) && slices.Equal(a.ExceptTools, b.ExceptTools)
	}) {
		t.Fatalf("ceiling = %+v, want %+v", got.Ceiling, want)
	}
}

// TestClassifyScheduleSetupError trusts the server's reason, not the code
// alone: both refusals are FAILED_PRECONDITION.
func TestClassifyScheduleSetupError(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want ScheduleSetupErrorKind
	}{
		{"unavailable", serverStatus(t, codes.FailedPrecondition, "schedule_setup_unavailable"), ScheduleSetupUnavailable},
		{"changed since read", serverStatus(t, codes.FailedPrecondition, "failed_precondition"), ScheduleSetupStale},
		{"untagged precondition", status.Error(codes.FailedPrecondition, "changed"), ScheduleSetupFailed},
		{"foreign domain", func() error {
			st, _ := status.New(codes.FailedPrecondition, "x").WithDetails(&errdetails.ErrorInfo{Domain: "example.com", Reason: "failed_precondition"})
			return st.Err()
		}(), ScheduleSetupFailed},
		{"broker unavailable", serverStatus(t, codes.Unavailable, "identity_broker_unavailable"), ScheduleSetupFailed},
		{"plain error", errors.New("boom"), ScheduleSetupFailed},
	} {
		if got := ClassifyScheduleSetupError(tc.err); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestScheduleSetupStates: only set_up is set up, and an unknown state is
// treated as not set up and holding no grant.
func TestScheduleSetupStates(t *testing.T) {
	for state, want := range map[string][2]bool{
		ScheduleSetupSetUp:             {true, true},
		ScheduleSetupExpired:           {false, true},
		ScheduleSetupChangedSinceSetup: {false, true},
		ScheduleSetupGrantLost:         {false, true},
		ScheduleSetupNotSetUp:          {false, false},
		ScheduleSetupRevoked:           {false, false},
		ScheduleSetupEnded:             {false, false},
		"future_state":                 {false, false},
	} {
		s := ScheduleSetup{State: state}
		if s.IsSetUp() != want[0] || s.HeldGrant() != want[1] {
			t.Errorf("%s: IsSetUp=%v HeldGrant=%v, want %v", state, s.IsSetUp(), s.HeldGrant(), want)
		}
	}
}
