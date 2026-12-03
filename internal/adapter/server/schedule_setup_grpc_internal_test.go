package server

import (
	"context"
	"net"
	"testing"

	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	"github.com/stacklok/mecatl/engine/session"
)

// aliceSetupToken is the bearer the test validator vouches for as setupAlice.
const aliceSetupToken = "alice-grpc-setup-token"

type aliceValidator struct{}

func (aliceValidator) Validate(_ context.Context, bearer string) (*session.Principal, error) {
	if bearer != aliceSetupToken {
		return nil, ErrIdentityUnavailable
	}
	return setupAlice, nil
}

// dialSchedules serves the fixture's service over a real gRPC server behind
// the authenticator, which verifies alice's bearer and puts it on the handler
// context as it does in production. The returned context carries that bearer.
func (f *setupFixture) dialSchedules(t *testing.T) (mecatlv1.ScheduleServiceClient, context.Context) {
	t.Helper()
	auth := NewAuthenticator(SecurityConfig{Validator: aliceValidator{}})
	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer(grpc.UnaryInterceptor(auth.UnaryInterceptor()), grpc.StreamInterceptor(auth.StreamInterceptor()))
	mecatlv1.RegisterScheduleServiceServer(gs, NewScheduleServer(f.svc))
	go func() { _ = gs.Serve(lis) }()
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() {
		_ = conn.Close()
		gs.Stop()
		_ = lis.Close()
	})
	ctx := metadata.AppendToOutgoingContext(t.Context(), "authorization", "Bearer "+aliceSetupToken)
	return mecatlv1.NewScheduleServiceClient(conn), ctx
}

// wantCode fails unless err is a gRPC status with code, and with the stable
// mecatl code reason when reason is not empty.
func wantCode(t *testing.T, err error, code codes.Code, reason string) {
	t.Helper()
	st, ok := status.FromError(err)
	if !ok || st.Code() != code {
		t.Fatalf("error = %v, want gRPC code %v", err, code)
	}
	if reason == "" {
		return
	}
	for _, d := range st.Details() {
		if info, ok := d.(*errdetails.ErrorInfo); ok && info.GetReason() == reason {
			return
		}
	}
	t.Fatalf("error %v carries no ErrorInfo reason %q", err, reason)
}

func getSchedule(ctx context.Context, t *testing.T, c mecatlv1.ScheduleServiceClient, name string) *mecatlv1.Schedule {
	t.Helper()
	resp, err := c.GetSchedule(ctx, &mecatlv1.GetScheduleRequest{Name: name})
	if err != nil {
		t.Fatalf("GetSchedule(%q): %v", name, err)
	}
	return resp.GetSchedule()
}

func TestScheduleSetupOverGRPCSetsUpAndRenews(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	client, ctx := f.dialSchedules(t)

	digest := getSchedule(ctx, t, client, "nightly").GetSetup().GetDigest()
	if digest == "" {
		t.Fatal("GetSchedule carries no setup digest")
	}
	resp, err := client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: digest})
	if err != nil {
		t.Fatalf("SetUpSchedule: %v", err)
	}
	if resp.GetSetup().GetState() != ScheduleSetupSetUp || resp.GetRenewal() {
		t.Fatalf("first setup = state %q, renewal %t; want set_up, false", resp.GetSetup().GetState(), resp.GetRenewal())
	}
	if len(f.broker.begins) != 1 || f.broker.begins[0].AccessToken.Value() != aliceSetupToken {
		t.Fatalf("begins = %d, want 1 carrying the request's bearer", len(f.broker.begins))
	}
	if got := getSchedule(ctx, t, client, "nightly").GetSetup().GetState(); got != ScheduleSetupSetUp {
		t.Fatalf("GetSchedule state after setup = %q, want set_up", got)
	}

	resp, err = client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: digest})
	if err != nil {
		t.Fatalf("second SetUpSchedule: %v", err)
	}
	if resp.GetSetup().GetState() != ScheduleSetupSetUp || !resp.GetRenewal() {
		t.Fatalf("second setup = state %q, renewal %t; want set_up, true", resp.GetSetup().GetState(), resp.GetRenewal())
	}
}

func TestScheduleSetupOverGRPCRefusesAStaleOrMissingDigest(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	client, ctx := f.dialSchedules(t)

	read := getSchedule(ctx, t, client, "nightly")
	oldDigest := read.GetSetup().GetDigest()
	spec := proto.Clone(read.GetSpec()).(*mecatlv1.ScheduleSpec)
	spec.Prompt = "close the stale issues"
	if _, err := client.UpdateSchedule(ctx, &mecatlv1.UpdateScheduleRequest{Spec: spec}); err != nil {
		t.Fatalf("UpdateSchedule: %v", err)
	}

	_, err := client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: oldDigest})
	wantCode(t, err, codes.FailedPrecondition, "")
	_, err = client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly"})
	wantCode(t, err, codes.InvalidArgument, "")
	if len(f.broker.begins) != 0 {
		t.Fatalf("broker begins = %d after refused setups, want none", len(f.broker.begins))
	}
}

func TestScheduleRevokeGrantOverGRPC(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	client, ctx := f.dialSchedules(t)
	digest := getSchedule(ctx, t, client, "nightly").GetSetup().GetDigest()
	if _, err := client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: digest}); err != nil {
		t.Fatalf("SetUpSchedule: %v", err)
	}
	if _, err := client.RevokeScheduleGrant(ctx, &mecatlv1.RevokeScheduleGrantRequest{Name: "nightly"}); err != nil {
		t.Fatalf("RevokeScheduleGrant: %v", err)
	}
	if got := getSchedule(ctx, t, client, "nightly").GetSetup().GetState(); got != ScheduleSetupRevoked {
		t.Fatalf("GetSchedule state after revoking = %q, want revoked", got)
	}
}

func TestScheduleSetupOverGRPCWhereGrantsAreOff(t *testing.T) {
	f := newSetupFixtureWith(t, false)
	f.create(t, "nightly")
	client, ctx := f.dialSchedules(t)

	_, err := client.RevokeScheduleGrant(ctx, &mecatlv1.RevokeScheduleGrantRequest{Name: "nightly"})
	wantCode(t, err, codes.FailedPrecondition, "schedule_setup_unavailable")
	_, err = client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: "any"})
	wantCode(t, err, codes.FailedPrecondition, "schedule_setup_unavailable")
	if got := getSchedule(ctx, t, client, "nightly"); got.GetSetup() != nil {
		t.Fatalf("GetSchedule carries setup %+v where grants are off", got.GetSetup())
	}
	list, err := client.ListSchedules(ctx, &mecatlv1.ListSchedulesRequest{})
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(list.GetSchedules()) != 1 || list.GetSchedules()[0].GetSetup() != nil {
		t.Fatalf("ListSchedules = %+v, want one schedule without setup", list.GetSchedules())
	}
}

func TestScheduleSetupStatusOverGRPCOnGetAndList(t *testing.T) {
	f := newSetupFixture(t)
	f.create(t, "nightly")
	f.create(t, "weekly")
	client, ctx := f.dialSchedules(t)
	digest := getSchedule(ctx, t, client, "nightly").GetSetup().GetDigest()
	if _, err := client.SetUpSchedule(ctx, &mecatlv1.SetUpScheduleRequest{Name: "nightly", ExpectedDigest: digest}); err != nil {
		t.Fatalf("SetUpSchedule: %v", err)
	}

	want := map[string]string{"nightly": ScheduleSetupSetUp, "weekly": ScheduleSetupNotSetUp}
	for name, state := range want {
		if got := getSchedule(ctx, t, client, name).GetSetup().GetState(); got != state {
			t.Fatalf("GetSchedule(%q) state = %q, want %q", name, got, state)
		}
	}
	list, err := client.ListSchedules(ctx, &mecatlv1.ListSchedulesRequest{})
	if err != nil {
		t.Fatalf("ListSchedules: %v", err)
	}
	if len(list.GetSchedules()) != len(want) {
		t.Fatalf("ListSchedules returned %d schedules, want %d", len(list.GetSchedules()), len(want))
	}
	for _, s := range list.GetSchedules() {
		name := s.GetSpec().GetName()
		if got := s.GetSetup().GetState(); got != want[name] {
			t.Fatalf("ListSchedules entry %q state = %q, want %q", name, got, want[name])
		}
	}
}
