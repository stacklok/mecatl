package client

import (
	"context"
	"net"
	"slices"
	"testing"
	"time"

	"google.golang.org/grpc"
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
	if s := mapSchedule(&mecatlv1.Schedule{Setup: &mecatlv1.ScheduleSetupStatus{State: "needs_setup"}}); s.Setup == nil || s.Setup.State != "needs_setup" || !s.Setup.Horizon.IsZero() {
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
