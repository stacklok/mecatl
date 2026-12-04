package client

import (
	"context"
	"errors"
	"fmt"
	"time"

	tea "charm.land/bubbletea/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/timestamppb"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

// The scheduled-tasks discovery + management surface (issue #234): a
// plain client-owned mirror of the schedule.proto value objects, the unary RPC
// wrappers that map proto → the structs, and the tea.Cmd constructors the ui's
// /schedule overlay calls. As with the rest of this package, NO proto type leaks
// past this file — the ui renders purely from the structs and msgs below, and
// the mapping is exercised offline against a fake client.
//
// Scope: the overlay lists/inspects/pauses/resumes/fires-now/deletes schedules,
// creates new ones through its Create form (issue #236), edits the fields that
// form authors (UpdateSchedule), and sets up, renews and revokes their grants.

// ScheduleTrigger is the sum type for a schedule's firing trigger: a cron
// expression OR a one-shot wall-clock instant. Exactly one is set (a zero OneShot
// means "not set"). Mirrors mecatlv1.TriggerSpec.
type ScheduleTrigger struct {
	Cron    string
	OneShot time.Time // zero = not set
}

// ScheduleSelector is the provider+model pair a schedule's fires run on. Both
// empty means "use the deployment default". Mirrors mecatlv1.ScheduleProviderSelector.
type ScheduleSelector struct {
	ProviderID string
	ModelID    string
}

// ScheduleSpec is the immutable definition of a schedule — the "what to run and
// when" half. Mirrors mecatlv1.ScheduleSpec, except that it models content
// parts only as a count. A spec read from the server keeps the server's spec
// as it was read, so an update sends back the parts, and any field this
// client does not know, as they were at that read, not as they are now.
type ScheduleSpec struct {
	Name      string
	Prompt    string
	Trigger   ScheduleTrigger
	Selector  ScheduleSelector
	Profile   string
	Mode      string
	Mutating  bool
	MaxFires  int32
	Misfire   string // canonical: "fire_once_now" (default) | "skip"
	Singleton bool
	Timezone  string
	CreatedAt time.Time
	// FireTimeout is the per-fire wall-clock deadline (issue #386). Zero means
	// "use the deployment default" (which may itself be zero for "no explicit
	// deadline"). Mirrors mecatlv1.ScheduleSpec.fire_timeout.
	FireTimeout time.Duration
	// Limits are the per-run budgets; zero means none.
	Limits ScheduleLimits
	// CarryContext gives each run the previous run's conversation as fenced,
	// untrusted context.
	CarryContext bool
	// OneShotRetry and OneShotMaxRetries are a one-shot's opt-in retries; a
	// cron trigger cannot have them, so the request clears them for one.
	OneShotRetry      bool
	OneShotMaxRetries int32
	// Parts counts the content parts (images or audio) sent with the prompt.
	// Read-only: an update sends back the parts as they were read.
	Parts int
	// wire is the spec as the server sent it; nil for a spec built locally.
	wire *mecatlv1.ScheduleSpec
	// version is the Schedule.version the spec was read at; an update sends
	// it as expected_version.
	version string
}

// ScheduleLimits are a schedule's per-run budgets. Mirrors mecatlv1.Limits.
type ScheduleLimits struct {
	MaxTurns               int32
	MaxToolCalls           int32
	MaxConsecutiveFailures int32
}

// ScheduleState is the durable FIRING state of a schedule — the mutable half that
// advances as the schedule fires. Mirrors mecatlv1.ScheduleState.
type ScheduleState struct {
	NextFireAt        time.Time
	LastFireAt        time.Time
	FireCount         int32
	Enabled           bool
	DeletionPending   bool
	LastFireSessionID string
	// LastFireStartedAt is when the current fire's run began (RecordFireStart),
	// the in-flight liveness marker. Zero means the run has not started. #386.
	LastFireStartedAt time.Time
	// LastFireProgressAt is the last observed progress instant for the current
	// fire. Zero means no progress observed. #386.
	LastFireProgressAt time.Time
	// FireDeadline is the current fire's wall-clock deadline (RecordFireStart).
	// Zero means no explicit deadline. #386.
	FireDeadline time.Time
}

// Schedule is the aggregate value object: the immutable Spec plus the durable
// State. Mirrors mecatlv1.Schedule.
type Schedule struct {
	Spec  ScheduleSpec
	State ScheduleState
	// Setup is whether the schedule is set up for its owner; nil when
	// the server reports none (no identity broker, or an older server).
	Setup *ScheduleSetup
}

// ScheduleSetup is whether a schedule is set up for its owner. Mirrors
// mecatlv1.ScheduleSetupStatus.
type ScheduleSetup struct {
	// State is "not_set_up", "changed_since_setup", "grant_lost", "set_up", "expired", "revoked", or "ended". A
	// client that does not recognise a state treats the schedule as not set up for its owner: it offers setup and
	// shows the state as it is, and never assumes the schedule is set up.
	State string
	// Horizon is when the grant ends; zero unless set up or expired.
	Horizon time.Time
	// LeftOut are the gateway servers setup left out.
	LeftOut []string
	// Digest is an opaque string naming the schedule's current run-defining
	// fields; send it back to SetUpSchedule as expectedDigest. Do not parse it.
	Digest string
	// Ceiling is the most the schedule's runs may use: the gateway servers
	// the definition they run allows. Meaningful only where the server
	// advertises schedule_setup_ceiling; there, empty means none.
	Ceiling []ScheduleCeilingServer
}

// ScheduleCeilingServer is one gateway server a schedule's runs may call.
// Mirrors mecatlv1.ScheduleCeilingServer.
type ScheduleCeilingServer struct {
	Server string
	// Tools, when not empty, are the only tools on Server the runs may call.
	Tools []string
	// ExceptTools are the tools on Server they may not call, when Tools is
	// empty.
	ExceptTools []string
}

// The setup states a server reports in ScheduleSetup.State.
const (
	ScheduleSetupNotSetUp          = "not_set_up"
	ScheduleSetupChangedSinceSetup = "changed_since_setup"
	ScheduleSetupGrantLost         = "grant_lost"
	ScheduleSetupSetUp             = "set_up"
	ScheduleSetupExpired           = "expired"
	ScheduleSetupRevoked           = "revoked"
	ScheduleSetupEnded             = "ended"
)

// IsSetUp reports whether the schedule's runs hold their owner's grant. Any
// other state, including one this client does not recognise, is not set up.
func (s ScheduleSetup) IsSetUp() bool { return s.State == ScheduleSetupSetUp }

// HeldGrant reports whether the schedule was set up and its grant is neither
// revoked nor ended, so revoking it has something to revoke.
func (s ScheduleSetup) HeldGrant() bool {
	switch s.State {
	case ScheduleSetupSetUp, ScheduleSetupExpired, ScheduleSetupChangedSinceSetup, ScheduleSetupGrantLost:
		return true
	default:
		return false
	}
}

// ScheduleFire is one fire record: the outcome of a single Claim→run→RecordFire
// cycle. Mirrors mecatlv1.ScheduleFire.
type ScheduleFire struct {
	ID           string
	ScheduleName string
	SessionID    string
	FiredAt      time.Time
	Stop         string
	Err          string
	// StartedAt is when the fire's run began (RecordFireStart). Zero on a
	// terminal-only fire. An in-flight fire has Stop empty + StartedAt set. #386.
	StartedAt time.Time
	// ProgressAt is the last observed progress instant for the fire. #386.
	ProgressAt time.Time
	// Deadline is the fire's wall-clock deadline (RecordFireStart). #386.
	Deadline time.Time
}

// SchedulesMsg carries a ListSchedules result for the /schedule overlay. Err is
// set on failure; the overlay surfaces it rather than silently degrading.
type SchedulesMsg struct {
	Schedules []Schedule
	Err       error
}

// ScheduleMsg carries a Get/Create/Update result for the /schedule overlay. Err
// is set on failure.
type ScheduleMsg struct {
	Schedule Schedule
	Err      error
}

// ScheduleFiresMsg carries a ListFires result for the /schedule overlay's inspect
// sub-view. Err is set on failure.
type ScheduleFiresMsg struct {
	Fires []ScheduleFire
	Err   error
}

// ScheduleSetupMsg carries a SetUpSchedule result. Renewal reports that the
// setup replaced a grant the schedule held. Err is set on failure; classify it
// with ClassifyScheduleSetupError.
type ScheduleSetupMsg struct {
	Name    string
	Setup   ScheduleSetup
	Renewal bool
	Err     error
}

// ScheduleActionRevoked is the ScheduleActionMsg action of a revoked grant.
const ScheduleActionRevoked = "revoked"

// ScheduleActionMsg carries the outcome of a pause/resume/delete/fire-now/revoke
// action. Action is "paused"/"resumed"/"deleted"/"fired"/"revoked"; FireID is set only for "fired"
// (the per-fire session id, pollable via GetFire). Err is set on failure.
type ScheduleActionMsg struct {
	Name   string
	Action string
	FireID string
	Err    error
}

// ListSchedules lists all stored schedules (the /schedule overlay's initial fetch).
func (c *Client) ListSchedules(ctx context.Context) ([]Schedule, error) {
	resp, err := c.scheduleSvc.ListSchedules(ctx, &mecatlv1.ListSchedulesRequest{})
	if err != nil {
		return nil, err
	}
	return mapSchedules(resp.GetSchedules()), nil
}

// GetSchedule returns the schedule stored under name (the inspect sub-view's
// refresh).
func (c *Client) GetSchedule(ctx context.Context, name string) (Schedule, error) {
	resp, err := c.scheduleSvc.GetSchedule(ctx, &mecatlv1.GetScheduleRequest{Name: name})
	if err != nil {
		return Schedule{}, err
	}
	return mapSchedule(resp.GetSchedule()), nil
}

// CreateSchedule saves a new schedule (an upsert by name) and returns the created
// aggregate. It is the SINGLE proto-build point for Create (scheduleSpecToProto).
// CreateScheduleCmd wraps it for the /schedule overlay's Create form.
func (c *Client) CreateSchedule(ctx context.Context, spec ScheduleSpec) (Schedule, error) {
	resp, err := c.scheduleSvc.CreateSchedule(ctx, &mecatlv1.CreateScheduleRequest{Spec: scheduleSpecToProto(spec)})
	if err != nil {
		return Schedule{}, err
	}
	return mapSchedule(resp.GetSchedule()), nil
}

// UpdateSchedule replaces the spec of the schedule named spec.Name, keeping its
// firing state, and returns the updated aggregate. A spec read from the server
// is sent with the version it was read at: a server with the
// schedule_update_precondition feature refuses it with ErrScheduleChanged when
// the schedule changed since, and with ErrScheduleGone when it was deleted. An
// older server ignores the version.
func (c *Client) UpdateSchedule(ctx context.Context, spec ScheduleSpec) (Schedule, error) {
	resp, err := c.scheduleSvc.UpdateSchedule(ctx, &mecatlv1.UpdateScheduleRequest{Spec: scheduleSpecToProto(spec), ExpectedVersion: spec.version})
	switch {
	case err == nil:
	case hasServerReason(err, codes.FailedPrecondition, "schedule_changed"):
		return Schedule{}, ErrScheduleChanged
	case spec.version != "" && status.Code(err) == codes.NotFound:
		return Schedule{}, ErrScheduleGone
	default:
		return Schedule{}, err
	}
	return mapSchedule(resp.GetSchedule()), nil
}

// DeleteSchedule removes the schedule stored under name. Idempotent.
func (c *Client) DeleteSchedule(ctx context.Context, name string) error {
	_, err := c.scheduleSvc.DeleteSchedule(ctx, &mecatlv1.DeleteScheduleRequest{Name: name})
	return err
}

// FireNow forces an immediate fire of the schedule, returning the per-fire
// session id (fire_id == session_id on the wire).
func (c *Client) FireNow(ctx context.Context, name string) (fireID, sessionID string, err error) {
	resp, err := c.scheduleSvc.FireNow(ctx, &mecatlv1.FireNowRequest{Name: name})
	if err != nil {
		return "", "", err
	}
	return resp.GetFireId(), resp.GetSessionId(), nil
}

// PauseSchedule disables a schedule without deleting it (Enabled=false).
func (c *Client) PauseSchedule(ctx context.Context, name string) error {
	_, err := c.scheduleSvc.PauseSchedule(ctx, &mecatlv1.PauseScheduleRequest{Name: name})
	return err
}

// ResumeSchedule re-enables a paused schedule (Enabled=true).
func (c *Client) ResumeSchedule(ctx context.Context, name string) error {
	_, err := c.scheduleSvc.ResumeSchedule(ctx, &mecatlv1.ResumeScheduleRequest{Name: name})
	return err
}

// SetUpSchedule sets up, or renews, the schedule's grant with this client's
// access token, which the server converts and so spends. A client whose token
// source can refresh does so itself before the call, so the call never sends a
// token an earlier call spent.
// renewal reports that the setup replaced a grant the schedule held.
// expectedDigest is the Digest of the schedule's Setup as its owner reviewed
// it; the server refuses with FAILED_PRECONDITION, without spending the
// token, when the schedule has changed since.
func (c *Client) SetUpSchedule(ctx context.Context, name, expectedDigest string) (setup ScheduleSetup, renewal bool, err error) {
	resp, err := c.scheduleSvc.SetUpSchedule(withFreshToken(ctx), &mecatlv1.SetUpScheduleRequest{Name: name, ExpectedDigest: expectedDigest})
	if err != nil {
		return ScheduleSetup{}, false, err
	}
	if s := mapScheduleSetup(resp.GetSetup()); s != nil {
		setup = *s
	}
	return setup, resp.GetRenewal(), nil
}

// RevokeScheduleGrant revokes the schedule's grant until it is set up again.
func (c *Client) RevokeScheduleGrant(ctx context.Context, name string) error {
	_, err := c.scheduleSvc.RevokeScheduleGrant(ctx, &mecatlv1.RevokeScheduleGrantRequest{Name: name})
	return err
}

// ListFires returns the fire records for a schedule (the inspect sub-view).
func (c *Client) ListFires(ctx context.Context, scheduleName string) ([]ScheduleFire, error) {
	resp, err := c.scheduleSvc.ListFires(ctx, &mecatlv1.ListFiresRequest{ScheduleName: scheduleName})
	if err != nil {
		return nil, err
	}
	return mapFires(resp.GetFires()), nil
}

// GetFire returns the fire record stored under fireID. Included for completeness
// (the overlay uses ListFires; a future per-fire drill-down would use this).
func (c *Client) GetFire(ctx context.Context, fireID string) (ScheduleFire, error) {
	resp, err := c.scheduleSvc.GetFire(ctx, &mecatlv1.GetFireRequest{FireId: fireID})
	if err != nil {
		return ScheduleFire{}, err
	}
	return mapFire(resp.GetFire()), nil
}

// ScheduleLister is the subset of *Client the ui's /schedule overlay needs.
// Splitting it out keeps the ui injectable with a fake for offline tests; *Client
// satisfies it.
type ScheduleLister interface {
	ListSchedules(ctx context.Context) ([]Schedule, error)
	GetSchedule(ctx context.Context, name string) (Schedule, error)
	CreateSchedule(ctx context.Context, spec ScheduleSpec) (Schedule, error)
	UpdateSchedule(ctx context.Context, spec ScheduleSpec) (Schedule, error)
	DeleteSchedule(ctx context.Context, name string) error
	FireNow(ctx context.Context, name string) (fireID, sessionID string, err error)
	PauseSchedule(ctx context.Context, name string) error
	ResumeSchedule(ctx context.Context, name string) error
	ListFires(ctx context.Context, scheduleName string) ([]ScheduleFire, error)
	SetUpSchedule(ctx context.Context, name, expectedDigest string) (ScheduleSetup, bool, error)
	RevokeScheduleGrant(ctx context.Context, name string) error
}

// compile-time assertion that *Client satisfies ScheduleLister.
var _ ScheduleLister = (*Client)(nil)

// ListSchedulesCmd fetches the schedule list off the update goroutine; the
// result (success or error) arrives as a SchedulesMsg.
func ListSchedulesCmd(ctx context.Context, c ScheduleLister) tea.Cmd {
	return func() tea.Msg {
		schedules, err := c.ListSchedules(ctx)
		if err != nil {
			return SchedulesMsg{Err: err}
		}
		return SchedulesMsg{Schedules: schedules}
	}
}

// GetScheduleCmd fetches a single schedule off the update goroutine; the result
// arrives as a ScheduleMsg.
func GetScheduleCmd(ctx context.Context, c ScheduleLister, name string) tea.Cmd {
	return func() tea.Msg {
		sched, err := c.GetSchedule(ctx, name)
		if err != nil {
			return ScheduleMsg{Err: err}
		}
		return ScheduleMsg{Schedule: sched}
	}
}

// CreateScheduleCmd creates a schedule off the update goroutine; the result
// arrives as a ScheduleMsg. The /schedule overlay's Create form (issue #236)
// calls it.
func CreateScheduleCmd(ctx context.Context, c ScheduleLister, spec ScheduleSpec) tea.Cmd {
	return func() tea.Msg {
		sched, err := c.CreateSchedule(ctx, spec)
		if err != nil {
			return ScheduleMsg{Err: err}
		}
		return ScheduleMsg{Schedule: sched}
	}
}

// ErrScheduleChanged and ErrScheduleGone refuse an edit whose schedule
// changed, or was deleted, on the server after it was read.
var (
	ErrScheduleChanged = errors.New("the schedule changed on the server since it was read")
	ErrScheduleGone    = errors.New("the schedule no longer exists on the server")
)

// UpdateScheduleCmd updates a schedule off the update goroutine; the result
// arrives as a ScheduleMsg. The /schedule overlay's Edit form calls it.
//
// An edit of a schedule that changed since it was read is refused with
// ErrScheduleChanged rather than reverting the change, and one of a deleted
// schedule with ErrScheduleGone. With serverChecks, the server advertising
// schedule_update_precondition, the server checks the version under the
// schedule's lock. Without it, a spec read from the server is first compared
// with the version the server holds now, which leaves a window between the
// two calls.
func UpdateScheduleCmd(ctx context.Context, c ScheduleLister, spec ScheduleSpec, serverChecks bool) tea.Cmd {
	return func() tea.Msg {
		if spec.wire != nil && !serverChecks {
			current, err := c.GetSchedule(ctx, spec.Name)
			switch {
			case status.Code(err) == codes.NotFound:
				return ScheduleMsg{Err: ErrScheduleGone}
			case err != nil:
				return ScheduleMsg{Err: fmt.Errorf("read the schedule before saving: %w", err)}
			case !proto.Equal(current.Spec.wire, spec.wire):
				return ScheduleMsg{Err: ErrScheduleChanged}
			}
		}
		sched, err := c.UpdateSchedule(ctx, spec)
		if err != nil {
			return ScheduleMsg{Err: err}
		}
		return ScheduleMsg{Schedule: sched}
	}
}

// SetUpScheduleCmd sets up, or renews, a schedule off the update goroutine,
// naming the digest its owner reviewed; the result arrives as a
// ScheduleSetupMsg.
func SetUpScheduleCmd(ctx context.Context, c ScheduleLister, name, expectedDigest string) tea.Cmd {
	return func() tea.Msg {
		setup, renewal, err := c.SetUpSchedule(ctx, name, expectedDigest)
		return ScheduleSetupMsg{Name: name, Setup: setup, Renewal: renewal, Err: err}
	}
}

// RevokeScheduleGrantCmd revokes a schedule's grant off the update goroutine;
// the result arrives as a ScheduleActionMsg{Action:"revoked"}.
func RevokeScheduleGrantCmd(ctx context.Context, c ScheduleLister, name string) tea.Cmd {
	return func() tea.Msg {
		err := c.RevokeScheduleGrant(ctx, name)
		return ScheduleActionMsg{Name: name, Action: ScheduleActionRevoked, Err: err}
	}
}

// DeleteScheduleCmd deletes a schedule off the update goroutine; the result
// arrives as a ScheduleActionMsg{Action:"deleted"}.
func DeleteScheduleCmd(ctx context.Context, c ScheduleLister, name string) tea.Cmd {
	return func() tea.Msg {
		err := c.DeleteSchedule(ctx, name)
		return ScheduleActionMsg{Name: name, Action: "deleted", Err: err}
	}
}

// FireNowCmd forces an immediate fire off the update goroutine; the result
// arrives as a ScheduleActionMsg{Action:"fired"} carrying the fire id.
func FireNowCmd(ctx context.Context, c ScheduleLister, name string) tea.Cmd {
	return func() tea.Msg {
		fireID, _, err := c.FireNow(ctx, name)
		return ScheduleActionMsg{Name: name, Action: "fired", FireID: fireID, Err: err}
	}
}

// PauseScheduleCmd pauses a schedule off the update goroutine; the result arrives
// as a ScheduleActionMsg{Action:"paused"}.
func PauseScheduleCmd(ctx context.Context, c ScheduleLister, name string) tea.Cmd {
	return func() tea.Msg {
		err := c.PauseSchedule(ctx, name)
		return ScheduleActionMsg{Name: name, Action: "paused", Err: err}
	}
}

// ResumeScheduleCmd resumes a schedule off the update goroutine; the result
// arrives as a ScheduleActionMsg{Action:"resumed"}.
func ResumeScheduleCmd(ctx context.Context, c ScheduleLister, name string) tea.Cmd {
	return func() tea.Msg {
		err := c.ResumeSchedule(ctx, name)
		return ScheduleActionMsg{Name: name, Action: "resumed", Err: err}
	}
}

// ListFiresCmd fetches a schedule's fire records off the update goroutine; the
// result arrives as a ScheduleFiresMsg.
func ListFiresCmd(ctx context.Context, c ScheduleLister, scheduleName string) tea.Cmd {
	return func() tea.Msg {
		fires, err := c.ListFires(ctx, scheduleName)
		if err != nil {
			return ScheduleFiresMsg{Err: err}
		}
		return ScheduleFiresMsg{Fires: fires}
	}
}

// mapSchedule maps a proto Schedule to the plain struct (nil-safe).
func mapSchedule(in *mecatlv1.Schedule) Schedule {
	if in == nil {
		return Schedule{}
	}
	spec := mapScheduleSpec(in.GetSpec())
	spec.version = in.GetVersion()
	return Schedule{Spec: spec, State: mapScheduleState(in.GetState()), Setup: mapScheduleSetup(in.GetSetup())}
}

// mapScheduleSetup maps a proto ScheduleSetupStatus to the plain struct; nil
// for none.
func mapScheduleSetup(in *mecatlv1.ScheduleSetupStatus) *ScheduleSetup {
	if in == nil {
		return nil
	}
	out := &ScheduleSetup{State: in.GetState(), LeftOut: in.GetLeftOut(), Digest: in.GetDigest()}
	if ts := in.GetHorizon(); ts != nil {
		out.Horizon = ts.AsTime()
	}
	for _, server := range in.GetCeiling() {
		out.Ceiling = append(out.Ceiling, ScheduleCeilingServer{Server: server.GetServer(), Tools: server.GetTools(), ExceptTools: server.GetExceptTools()})
	}
	return out
}

// mapSchedules maps proto Schedules to the plain structs (nil-safe, fresh slice).
func mapSchedules(in []*mecatlv1.Schedule) []Schedule {
	out := make([]Schedule, 0, len(in))
	for _, s := range in {
		out = append(out, mapSchedule(s))
	}
	return out
}

// mapScheduleSpec maps a proto ScheduleSpec to the plain struct (nil-safe).
func mapScheduleSpec(in *mecatlv1.ScheduleSpec) ScheduleSpec {
	if in == nil {
		return ScheduleSpec{}
	}
	out := ScheduleSpec{
		Name:      in.GetName(),
		Prompt:    in.GetPrompt(),
		Profile:   in.GetProfile(),
		Mode:      modeStringFromProto(in.GetMode()),
		Mutating:  in.GetMutating(),
		MaxFires:  in.GetMaxFires(),
		Misfire:   misfireStringFromProto(in.GetMisfire()),
		Singleton: in.GetSingleton(),
		Timezone:  in.GetTimezone(),
		Limits: ScheduleLimits{
			MaxTurns:               in.GetLimits().GetMaxTurns(),
			MaxToolCalls:           in.GetLimits().GetMaxToolCalls(),
			MaxConsecutiveFailures: in.GetLimits().GetMaxConsecutiveFailures(),
		},
		CarryContext:      in.GetCarryContext(),
		OneShotRetry:      in.GetOneShotRetry(),
		OneShotMaxRetries: in.GetOneShotMaxRetries(),
		Parts:             len(in.GetParts()),
		wire:              in,
	}
	if t := in.GetTrigger(); t != nil {
		out.Trigger = ScheduleTrigger{Cron: t.GetCron()}
		if ts := t.GetOneShot(); ts != nil {
			out.Trigger.OneShot = ts.AsTime()
		}
	}
	if sel := in.GetSelector(); sel != nil {
		out.Selector = ScheduleSelector{ProviderID: sel.GetProviderId(), ModelID: sel.GetModelId()}
	}
	if ca := in.GetCreatedAt(); ca != nil {
		out.CreatedAt = ca.AsTime()
	}
	if d := in.GetFireTimeout(); d != nil {
		out.FireTimeout = d.AsDuration()
	}
	return out
}

// mapScheduleState maps a proto ScheduleState to the plain struct (nil-safe).
func mapScheduleState(in *mecatlv1.ScheduleState) ScheduleState {
	if in == nil {
		return ScheduleState{}
	}
	out := ScheduleState{
		FireCount:         in.GetFireCount(),
		Enabled:           in.GetEnabled(),
		DeletionPending:   in.GetDeletionPending(),
		LastFireSessionID: in.GetLastFireSessionId(),
	}
	if ts := in.GetNextFireAt(); ts != nil {
		out.NextFireAt = ts.AsTime()
	}
	if ts := in.GetLastFireAt(); ts != nil {
		out.LastFireAt = ts.AsTime()
	}
	if ts := in.GetLastFireStartedAt(); ts != nil {
		out.LastFireStartedAt = ts.AsTime()
	}
	if ts := in.GetLastFireProgressAt(); ts != nil {
		out.LastFireProgressAt = ts.AsTime()
	}
	if ts := in.GetFireDeadline(); ts != nil {
		out.FireDeadline = ts.AsTime()
	}
	return out
}

// mapFire maps a proto ScheduleFire to the plain struct (nil-safe).
func mapFire(in *mecatlv1.ScheduleFire) ScheduleFire {
	if in == nil {
		return ScheduleFire{}
	}
	out := ScheduleFire{
		ID:           in.GetId(),
		ScheduleName: in.GetScheduleName(),
		SessionID:    in.GetSessionId(),
		Stop:         in.GetStop(),
		Err:          in.GetErr(),
	}
	if ts := in.GetFiredAt(); ts != nil {
		out.FiredAt = ts.AsTime()
	}
	if ts := in.GetStartedAt(); ts != nil {
		out.StartedAt = ts.AsTime()
	}
	if ts := in.GetProgressAt(); ts != nil {
		out.ProgressAt = ts.AsTime()
	}
	if ts := in.GetDeadline(); ts != nil {
		out.Deadline = ts.AsTime()
	}
	return out
}

// mapFires maps proto ScheduleFires to the plain structs (nil-safe, fresh slice).
func mapFires(in []*mecatlv1.ScheduleFire) []ScheduleFire {
	out := make([]ScheduleFire, 0, len(in))
	for _, f := range in {
		out = append(out, mapFire(f))
	}
	return out
}

// scheduleSpecToProto maps the plain ScheduleSpec to its proto projection — the
// ONE proto-build point for Create. Trigger is set when either Cron or OneShot is
// non-zero; Selector when either id is non-empty; CreatedAt when non-zero (the
// create-seam stamps it itself, so a caller need not set it). A spec read from
// the server keeps its unmodelled fields (see the ScheduleSpec doc comment).
func scheduleSpecToProto(in ScheduleSpec) *mecatlv1.ScheduleSpec {
	out := &mecatlv1.ScheduleSpec{}
	if in.wire != nil {
		// Start from the server's spec so the parts, and fields this client
		// does not know, survive an update; every modelled field is
		// overwritten below.
		out, _ = proto.Clone(in.wire).(*mecatlv1.ScheduleSpec)
		out.Trigger, out.Selector, out.CreatedAt, out.FireTimeout, out.Limits = nil, nil, nil, nil, nil
		out.Owner = nil // the server keeps the owner; the client never authors it
	}
	out.Name, out.Prompt, out.Profile = in.Name, in.Prompt, in.Profile
	out.Mode, out.Mutating = modeToProtoFromString(in.Mode), in.Mutating
	out.MaxFires, out.Misfire = in.MaxFires, misfireToProtoFromString(in.Misfire)
	out.Singleton, out.Timezone = in.Singleton, in.Timezone
	out.CarryContext = in.CarryContext
	out.OneShotRetry, out.OneShotMaxRetries = in.OneShotRetry, in.OneShotMaxRetries
	if in.Trigger.Cron != "" {
		// The server rejects one-shot retries on a cron trigger, so an edit
		// that turns a one-shot into a cron schedule drops them.
		out.OneShotRetry, out.OneShotMaxRetries = false, 0
	}
	if in.Limits != (ScheduleLimits{}) {
		out.Limits = &mecatlv1.Limits{
			MaxTurns:               in.Limits.MaxTurns,
			MaxToolCalls:           in.Limits.MaxToolCalls,
			MaxConsecutiveFailures: in.Limits.MaxConsecutiveFailures,
		}
	}
	if in.Trigger.Cron != "" || !in.Trigger.OneShot.IsZero() {
		out.Trigger = &mecatlv1.TriggerSpec{Cron: in.Trigger.Cron}
		if !in.Trigger.OneShot.IsZero() {
			out.Trigger.OneShot = timestamppb.New(in.Trigger.OneShot)
		}
	}
	if in.Selector.ProviderID != "" || in.Selector.ModelID != "" {
		out.Selector = &mecatlv1.ScheduleProviderSelector{
			ProviderId: in.Selector.ProviderID,
			ModelId:    in.Selector.ModelID,
		}
	}
	if !in.CreatedAt.IsZero() {
		out.CreatedAt = timestamppb.New(in.CreatedAt)
	}
	if in.FireTimeout > 0 {
		out.FireTimeout = durationpb.New(in.FireTimeout)
	}
	return out
}

// misfireStringFromProto maps the proto MisfirePolicy enum to the canonical
// string ("fire_once_now" / "skip"), defaulting UNSPECIFIED to the zero value's
// default (fire_once_now).
func misfireStringFromProto(m mecatlv1.MisfirePolicy) string {
	switch m {
	case mecatlv1.MisfirePolicy_MISFIRE_SKIP:
		return "skip"
	default:
		return "fire_once_now"
	}
}

// misfireToProtoFromString maps the canonical string to the proto enum. An
// unknown value defaults to FIRE_ONCE_NOW (the wire default).
func misfireToProtoFromString(s string) mecatlv1.MisfirePolicy {
	switch s {
	case "skip":
		return mecatlv1.MisfirePolicy_MISFIRE_SKIP
	default:
		return mecatlv1.MisfirePolicy_MISFIRE_FIRE_ONCE_NOW
	}
}

// modeStringFromProto maps a schedule's proto PermissionMode to the canonical UI
// string, reusing ModeString (the harness-mode discipline). UNSPECIFIED maps to
// "": the schedule fires in the server's default session mode, which the client
// does not know, so it must not be shown as "default".
func modeStringFromProto(m mecatlv1.PermissionMode) string {
	if m == mecatlv1.PermissionMode_PERMISSION_MODE_UNSPECIFIED {
		return ""
	}
	return ModeString(m)
}

// modeToProtoFromString maps a schedule's UI mode string to the proto enum. An
// empty mode goes out as UNSPECIFIED so the server's default session mode
// applies; it is deliberately not ModeFromString(""), which other callers rely
// on to mean DEFAULT. Any other value reuses ModeFromString.
func modeToProtoFromString(s string) mecatlv1.PermissionMode {
	if s == "" {
		return mecatlv1.PermissionMode_PERMISSION_MODE_UNSPECIFIED
	}
	return ModeFromString(s)
}
