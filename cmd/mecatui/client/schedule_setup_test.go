package client

import (
	"context"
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
