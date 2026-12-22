package session

import (
	"context"
	"errors"
	"math"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/contentid"
	"github.com/stacklok/mecatl/engine/kernel/history"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// ErrTransition identifies illegal lifecycle ordering or input ownership.
var ErrTransition = errors.New("illegal session transition")

// ErrIdentity identifies scope, ancestry, sequence or canonical reference mismatch.
var ErrIdentity = errors.New("session history identity mismatch")

// Session owns accepted state and submission for one bound History. Construct it
// with New or Load; zero is unusable. Callers serialize operations and keep borrowed
// inputs stable during calls. Do not copy a Session after use. It provides no
// automatic retries, execution, interruption or exclusive writer fencing.
type Session struct {
	history *history.History
	policy  Policy
	config  Config
	state   sessionState
	batch   *SessionCommit
	reload  bool
}

// sessionState owns append-only accepted backing storage and admission counters.
// Published prefixes and their DTOs are immutable; candidates stage only new facts.
type sessionState struct {
	view         Snapshot
	records      int
	payloadBytes uint64
}

// validateSessionID checks the Session-owned identity grammar, including its kind.
func validateSessionID(id sessionid.SessionID) error {
	if _, err := sessionid.ParseSessionID(id.String()); err != nil {
		return errors.New("invalid session history ID")
	}
	return nil
}

// New binds a History and scope with copied explicit construction config, without
// I/O or clock sampling. Invalid Config.Policy returns nil, ErrInvalidPolicy; zero
// config InstanceID returns nil, ErrInvalidConfig; nil History or invalid scope
// returns nil, ErrIdentity. Creation must be added to the first batch.
func New(h *history.History, id sessionid.SessionID, config Config) (*Session, error) {
	if err := config.Policy.Validate(); err != nil {
		return nil, err
	}
	if h == nil {
		return nil, ErrIdentity
	}
	if err := validateSessionID(id); err != nil {
		return nil, ErrIdentity
	}
	config, err := config.normalized()
	if err != nil {
		return nil, err
	}
	return &Session{history: h, policy: config.Policy, config: config, state: sessionState{view: Snapshot{sessionID: id}}}, nil
}

// loadError preserves the storage cause without projecting backend-controlled
// text into a session error. Loading makes no writes or acceptance claims.
type loadError struct{ cause error }

func (loadError) Error() string   { return "session load failed" }
func (e loadError) Unwrap() error { return e.cause }

// Load constructs a new bound Session by pinning History's accepted head and
// replaying verified pages from genesis through that endpoint. Later appends are
// not included. Active runs stay active; loading never writes, interrupts, retries
// an old submission or grants exclusive writer ownership. Config is copied and
// normalized without sampling; its Policy applies to replay and future authoring,
// while replay preserves stored metadata. Replay enforces hard bounds, not soft
// write admission or future closeout room. Unknown histories return
// history.ErrNotFound, not an uncreated session.
// Any error returns nil, never a partially reconstructed object.
func Load(ctx context.Context, h *history.History, id sessionid.SessionID, config Config) (*Session, error) {
	s, err := New(h, id, config)
	if err != nil {
		return nil, err
	}
	if err := s.replay(ctx); err != nil {
		return nil, err
	}
	return s, nil
}

// LoadSnapshot reconstructs an immutable Snapshot by pinning History's accepted
// head and replaying verified pages from genesis through that endpoint, without
// requiring a writer Config, InstanceID, clock, or mutable Session handle.
// Later appends are not included. Active runs stay active; loading never writes,
// interrupts, retries an old submission, or grants execution or write authority.
// Policy applies to replay, enforcing hard bounds rather than soft write admission
// or future closeout room, while preserving stored metadata. Invalid Policy returns
// zero, ErrInvalidPolicy; nil History or invalid scope returns zero, ErrIdentity;
// unknown histories return history.ErrNotFound. Any error returns the zero Snapshot,
// never a partial or scoped view.
func LoadSnapshot(ctx context.Context, h *history.History, id sessionid.SessionID, policy Policy) (Snapshot, error) {
	if err := policy.Validate(); err != nil {
		return Snapshot{}, err
	}
	if h == nil {
		return Snapshot{}, ErrIdentity
	}
	if err := validateSessionID(id); err != nil {
		return Snapshot{}, ErrIdentity
	}
	s := Session{history: h, policy: policy, state: sessionState{view: Snapshot{sessionID: id}}}
	if err := s.replay(ctx); err != nil {
		return Snapshot{}, err
	}
	return s.state.view, nil
}

// replay pins History's accepted head once and applies verified pages from genesis
// through that endpoint into s. It never writes or relaxes hard policy bounds.
func (s *Session) replay(ctx context.Context) error {
	id := s.state.view.sessionID.ResourceID()
	endpoint, err := s.history.Head(ctx, id)
	if err != nil {
		return loadError{cause: err}
	}
	// History requires an explicit positive page count, with no default. One
	// commit respects every valid History policy; its byte bounds still apply.
	request := history.ReadRequest{Through: endpoint, MaxCommits: 1}
	for request.After != endpoint {
		page, err := s.history.Read(ctx, id, request)
		if err != nil {
			return loadError{cause: err}
		}
		for _, c := range page.Commits {
			if err := s.apply(c); err != nil {
				return err
			}
		}
		request.After = page.Next
	}
	if s.state.view.head != endpoint {
		return ErrIdentity
	}
	return nil
}

// Snapshot captures accepted slice bounds and scalars in O(1), without copying
// records or payloads. Capture must be serialized with all other Session calls;
// subsequent reads of the returned handle may run concurrently with appends.
// A zero Session returns the zero handle.
func (s *Session) Snapshot() Snapshot { return s.state.view }

// prepareEnding deterministically sizes a minimal exceptional terminal envelope
// with maximum-width diagnostic metadata, without I/O or clock sampling. Idle
// returns zero. Reservation uses the minimal soft-limit-bypass reasons (Limit
// and CaptureFailed); capacity does not guarantee backend availability.
func (s *Session) prepareEnding(reason RunEndedReason) (prepared, error) {
	if err := s.writeBarrier(); err != nil {
		return prepared{}, err
	}
	if err := s.policy.Validate(); err != nil {
		return prepared{}, err
	}
	if s.state.view.lifecycle.activeRun == (RunID{}) {
		return prepared{}, nil
	}
	r, err := newRunEndedRecord(RunEnded{Reason: reason, BulkToolCloseout: true}, s.state.view.lifecycle.activeRun, s.policy.PayloadLimits)
	if err != nil {
		return prepared{}, err
	}
	// Future authoring may use any valid timestamp or writer ID. Reserve their
	// maximum CBOR widths, independently of the live writer's clock and identity.
	r.value.Timestamp = math.MinInt64
	return s.prepare([]*materializedRecord{r}, math.MinInt64, math.MaxUint64)
}

// prepare deterministically assembles owner-validated immutable backing with
// explicitly supplied metadata, also while submission holds its batch's slot.
// It never samples a clock. It supplies enclosing Session scope; payload references
// are destination-run-relative and carry no origin provenance.
func (s *Session) prepare(records []*materializedRecord, timestamp int64, instanceID uint64) (prepared, error) {
	if err := s.policy.Validate(); err != nil {
		return prepared{}, err
	}
	ordinary := len(records) != 1 || !records[0].minimalEnding()
	if err := s.admit(len(records), 0, ordinary); err != nil {
		return prepared{}, err
	}
	var total uint64
	for _, r := range records {
		if r == nil {
			return prepared{}, codec.ErrInvalidData
		}
		if uint64(len(r.value.Payload)) > s.policy.MaxPayloadBytes-total || len(r.value.Payload) > s.policy.PayloadLimits.MaxBytes {
			return prepared{}, codec.ErrLimitExceeded
		}
		total += uint64(len(r.value.Payload))
	}
	if err := s.admit(len(records), total, ordinary); err != nil {
		return prepared{}, err
	}
	v := s.state.view
	if v.head.Sequence == math.MaxInt64 {
		return prepared{}, codec.ErrLimitExceeded
	}
	c := format.Commit{FormatVersion: 1, Timestamp: timestamp, InstanceID: instanceID, Sequence: v.head.Sequence + 1, Records: make([]format.Record, len(records))}
	if v.head == (history.CommitRef{}) {
		c.HistoryID = new(v.sessionID.ResourceID())
	} else {
		c.Parent = new(v.head.CID)
	}
	for i, r := range records {
		c.Records[i] = r.value
	}
	ref, err := s.verifyCommit(c, nil)
	if err != nil {
		return prepared{}, err
	}
	if s.history != nil {
		if _, err := s.history.Identify(v.sessionID.ResourceID(), c); err != nil {
			return prepared{}, err
		}
	}
	if err := s.preflight(records, ref, total); err != nil {
		return prepared{}, err
	}
	return prepared{commit: c, ref: ref}, nil
}

// apply is the common verified publication path for submit and fresh replay.
// Callers establish storage acceptance and own batch-slot coordination. Canonical
// ancestry, hard limits, payloads and transitions are rechecked without I/O; any
// failure preserves prior state. Replay needs no soft admission or future ending
// headroom. Publication occurs only after complete candidate validation.
func (s *Session) apply(accepted history.Commit) error {
	if err := s.policy.Validate(); err != nil {
		return err
	}
	candidate, _, err := s.evaluate(accepted.Commit, &accepted.Ref)
	if err != nil {
		return err
	}
	s.state = candidate
	return nil
}

// evaluate stages only new records and locators after hard admission and
// canonical identity checks. Replay requires no hypothetical future write room.
func (s *Session) evaluate(c format.Commit, expected *history.CommitRef) (sessionState, history.CommitRef, error) {
	if err := s.admit(len(c.Records), 0, false); err != nil {
		return sessionState{}, history.CommitRef{}, err
	}
	var total uint64
	for _, r := range c.Records {
		if uint64(len(r.Payload)) > s.policy.MaxPayloadBytes-total || len(r.Payload) > s.policy.PayloadLimits.MaxBytes {
			return sessionState{}, history.CommitRef{}, codec.ErrLimitExceeded
		}
		total += uint64(len(r.Payload))
	}
	if err := s.admit(len(c.Records), total, false); err != nil {
		return sessionState{}, history.CommitRef{}, err
	}
	ref, err := s.verifyCommit(c, expected)
	if err != nil {
		return sessionState{}, history.CommitRef{}, err
	}
	candidate := s.state
	admission := newAdmission(candidate.view)
	staged := make([]*materializedRecord, len(c.Records))
	metadata := &CommitMetadata{ref: ref, timestamp: c.Timestamp, instanceID: c.InstanceID}
	var runs []runEntry
	var endings []*materializedRecord
	var inputs []int
	for i, r := range c.Records {
		fact, err := decodeMaterialized(r, s.policy.PayloadLimits)
		if err != nil {
			return sessionState{}, history.CommitRef{}, err
		}
		if err := admission.admit(candidate.view.sessionID, fact); err != nil {
			return sessionState{}, history.CommitRef{}, err
		}
		fact.commit = metadata
		staged[i] = fact
		position := len(candidate.view.records) + i
		switch r.Kind {
		case sessionformat.KindRunStarted:
			runs = append(runs, runEntry{id: admission.candidate.activeRun, recordStart: position, inputStart: len(candidate.view.inputs) + len(inputs)})
		case sessionformat.KindRunEnded:
			endings = append(endings, fact)
		case sessionformat.KindUserInput:
			inputs = append(inputs, position)
		case sessionformat.KindUserInstructions:
			candidate.view.userInstructions = fact
		case sessionformat.KindRootInstructions:
			candidate.view.rootInstructions = fact
		case sessionformat.KindToolCatalog:
			candidate.view.catalog = fact
		case sessionformat.KindModelBinding:
			candidate.view.binding = fact
		}
	}
	candidate.records += len(c.Records)
	candidate.payloadBytes += total
	entry := commitEntry{ref: ref, metadata: metadata, formatVersion: c.FormatVersion, recordStart: len(candidate.view.records), recordCount: len(staged)}
	if c.HistoryID != nil {
		entry.sessionID = candidate.view.sessionID
	}
	if c.Parent != nil {
		entry.parent = *c.Parent
	}
	// Publication begins here: only non-failing appends and scalar assignment
	// remain. No published prefix element or decoded DTO is ever changed.
	v := &candidate.view
	v.commits = append(v.commits, entry)
	v.records = append(v.records, staged...)
	v.runs = append(v.runs, runs...)
	v.runEndings = append(v.runEndings, endings...)
	v.finalRequests = append(v.finalRequests, admission.stagedRequests...)
	v.inputs = append(v.inputs, inputs...)
	v.lifecycle = admission.candidate
	v.head = ref
	return candidate, ref, nil
}

// verifyCommit checks ancestry and bounded canonical envelope identity before
// decoding or allocating candidate storage.
func (s *Session) verifyCommit(c format.Commit, expected *history.CommitRef) (history.CommitRef, error) {
	if err := s.checkAncestry(c, expected); err != nil {
		return history.CommitRef{}, err
	}
	wire, err := codec.Encode(c, s.policy.CommitLimits)
	if err != nil {
		return history.CommitRef{}, err
	}
	if expected != nil && contentid.Verify(wire, expected.CID) != nil {
		return history.CommitRef{}, ErrIdentity
	}
	return history.CommitRef{Sequence: c.Sequence, CID: contentid.Sum(wire)}, nil
}

// checkAncestry requires an exact next ordinal and parent, not just a valid DTO.
// Sequence exhaustion is an operational limit; reapplication is a stale identity.
func (s *Session) checkAncestry(c format.Commit, expected *history.CommitRef) error {
	v := s.state.view
	if v.head.Sequence == math.MaxInt64 {
		return codec.ErrLimitExceeded
	}
	if c.Sequence != v.head.Sequence+1 || (expected != nil && expected.Sequence != c.Sequence) {
		return ErrIdentity
	}
	if v.head == (history.CommitRef{}) {
		if c.HistoryID == nil || *c.HistoryID != v.sessionID.ResourceID() || c.Parent != nil {
			return ErrIdentity
		}
	} else if c.HistoryID != nil || c.Parent == nil || *c.Parent != v.head.CID {
		return ErrIdentity
	}
	return nil
}

// admit bounds the entire retained candidate before any payload decode or clone.
// Subtraction and division keep extreme policies safe on both 32- and 64-bit hosts.
func (s *Session) admit(count int, payloadBytes uint64, ordinary bool) error {
	if count == 0 {
		return codec.ErrInvalidData
	}
	p := s.policy
	recordLimit, byteLimit, workLimit := p.MaxRetainedRecords, p.MaxPayloadBytes, p.MaxDecodedWork
	if ordinary {
		recordLimit, byteLimit, workLimit = p.SoftMaxRetainedRecords, p.SoftMaxPayloadBytes, p.SoftMaxDecodedWork
	}
	if count > p.MaxRecordsPerCommit || s.state.records > recordLimit || count > recordLimit-s.state.records ||
		s.state.payloadBytes > byteLimit || payloadBytes > byteLimit-s.state.payloadBytes {
		return codec.ErrLimitExceeded
	}
	n := uint64(s.state.records + count) //nolint:gosec // Nonnegative counts sum to at most the validated retained limit.
	remaining := workLimit / n
	for _, ceiling := range [...]int{p.PayloadLimits.MaxBytes, p.PayloadLimits.MaxNodes, p.PayloadLimits.MaxCollectionElements} {
		units := uint64(ceiling) //nolint:gosec // Policy validation requires every ceiling to be positive.
		if units > remaining {
			return codec.ErrLimitExceeded
		}
		remaining -= units
	}
	return nil
}
