package session

import (
	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/history/format"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/engine/kernel/session/id"
)

// UsageDefinition is immutable first-record metadata with Session-relative run
// and run-relative request correlation components. Assignment shares optional
// components; Clone detaches them. Zero is invalid. UsageDefinitionView supplies
// scoped identities.
type UsageDefinition = sessionformat.UsageDefinition

const (
	// UsagePurposeMain labels conversational model work, without reserved authority.
	UsagePurposeMain = sessionformat.UsagePurposeMain
)

// AddUsage allocates a provisional Session-wide identity with an active report.
// At most one correlation may be supplied; a request supplies its run. Nil/nil
// denotes Session-level work; non-nil IDs must be valid in this Session.
// Correlation must precede this addition in accepted history or this batch, but
// need not be active or have an outcome. Scope is checked before payloads. Failure
// returns zero and consumes nothing; success owns the report backing but
// establishes no acceptance until SubmitCommit succeeds.
func (b *SessionCommit) AddUsage(run *RunID, request *ModelRequestID, purpose string, report UsageReport) (UsageID, error) {
	if err := b.check(true); err != nil {
		return UsageID{}, err
	}
	if run != nil && request != nil {
		return UsageID{}, codec.ErrInvalidData
	}
	definition := UsageDefinition{Purpose: purpose}
	if request != nil {
		if request.Validate() != nil {
			return UsageID{}, codec.ErrInvalidData
		}
		if request.runID.sessionID != b.owner.state.view.sessionID {
			return UsageID{}, ErrIdentity
		}
		definition.RunID = new(request.runID.ordinal)
		definition.RequestID = new(request.requestOrdinal)
	}
	if run != nil {
		if run.Validate() != nil {
			return UsageID{}, codec.ErrInvalidData
		}
		if run.sessionID != b.owner.state.view.sessionID {
			return UsageID{}, ErrIdentity
		}
		definition.RunID = new(run.ordinal)
	}
	ordinal, err := nextOrdinal(b.admission.candidate.usages)
	if err != nil {
		return UsageID{}, err
	}
	id := UsageID{sessionID: b.owner.state.view.sessionID, usageOrdinal: ordinal}
	if err := b.add(newUsageRecord(sessionformat.Usage{ID: ordinal, Definition: &definition, Report: report}, b.owner.policy.PayloadLimits)); err != nil {
		return UsageID{}, err
	}
	return id, nil
}

// ReplaceUsage adds a complete report for an identity introduced in accepted
// history or earlier in this batch. It never merges fields or changes metadata;
// decreases, duplicates, withdrawal and restoration are legal. Scope is checked
// before payloads. Failure changes neither earlier additions nor accepted facts.
func (b *SessionCommit) ReplaceUsage(id UsageID, report UsageReport) error {
	if err := b.check(true); err != nil {
		return err
	}
	if id.Validate() != nil {
		return codec.ErrInvalidData
	}
	if id.sessionID != b.owner.state.view.sessionID {
		return ErrIdentity
	}
	return b.add(newUsageRecord(sessionformat.Usage{ID: id.usageOrdinal, Report: report}, b.owner.policy.PayloadLimits))
}

// UsageView retains immutable record backing and enclosing Session scope for its
// lifetime. Zero has zero ID, no definition and an invalid zero report. Navigation
// is O(1) without sibling clones; MutableClone detaches the payload, not enclosing
// scope.
//
//dtogen:include
type UsageView struct {
	scope sessionid.SessionID
	value *sessionformat.Usage
}

// ID returns the full scoped usage identity, or zero for a zero view.
func (v UsageView) ID() UsageID {
	if v.value == nil {
		return UsageID{}
	}
	return UsageID{sessionID: v.scope, usageOrdinal: v.value.ID}
}

// Definition returns optional first-record metadata, preserving enclosing Session
// scope. Absence returns a zero view, false; no historical lookup is performed.
func (v UsageView) Definition() (UsageDefinitionView, bool) {
	if v.value == nil || v.value.Definition == nil {
		return UsageDefinitionView{}, false
	}
	return UsageDefinitionView{scope: v.scope, value: v.value.Definition}, true
}

// UsageDefinitionView retains immutable first-record metadata and Session scope
// for its lifetime. Zero returns empty scalars and absent correlations. Navigation
// is O(1) without cloning siblings. MutableClone exports relative DTO components,
// not the enclosing Session scope.
//
//dtogen:include
type UsageDefinitionView struct {
	scope sessionid.SessionID
	value *sessionformat.UsageDefinition
}

// RunID returns optional fully scoped run correlation, including when a request
// is correlated. Absence or a zero view returns zero, false.
func (v UsageDefinitionView) RunID() (RunID, bool) {
	if v.value == nil || v.value.RunID == nil {
		return RunID{}, false
	}
	return RunID{sessionID: v.scope, ordinal: *v.value.RunID}, true
}

// RequestID returns optional fully scoped request correlation. Absence or a zero
// view returns zero, false. Valid backing requires an enclosing RunID.
func (v UsageDefinitionView) RequestID() (ModelRequestID, bool) {
	if v.value == nil || v.value.RequestID == nil || v.value.RunID == nil {
		return ModelRequestID{}, false
	}
	return requestID(v.scope, *v.value.RunID, *v.value.RequestID), true
}

// --- Package-internal caller surface ---

// admitUsage checks contiguous first definitions and preceding correlation in O(1).
// Request ordinals are contiguous per run: superseded runs have final counts,
// and the latest run retains its candidate count even after ending.
func (a *admissionContext) admitUsage(v sessionformat.Usage) error {
	s := &a.candidate
	if !s.created {
		return ErrTransition
	}
	if v.Definition == nil {
		if v.ID == 0 || v.ID > s.usages {
			return ErrTransition
		}
		return nil
	}
	next, err := nextOrdinal(s.usages)
	if err != nil {
		return err
	}
	if v.ID != next {
		return ErrTransition
	}
	d := v.Definition
	if d.RunID != nil && (*d.RunID == 0 || *d.RunID > s.runs) {
		return ErrTransition
	}
	if d.RequestID != nil {
		requests := s.requests
		if *d.RunID < s.runs {
			index := *d.RunID - 1
			if index < uint64(len(a.acceptedRequests)) {
				requests = a.acceptedRequests[index]
			} else {
				requests = a.stagedRequests[index-uint64(len(a.acceptedRequests))]
			}
		}
		if *d.RequestID == 0 || *d.RequestID > requests {
			return ErrTransition
		}
	}
	s.usages = next
	return nil
}

// --- File-private helpers ---

// newUsageRecord bounds caller storage before encoding and detaches all leaves.
func newUsageRecord(v sessionformat.Usage, limits codec.Limits) (*materializedRecord, error) {
	b := newValueBudget(limits)
	if v.Definition != nil {
		b.pointer()
		b.text(v.Definition.Purpose)
	}
	b.text(string(v.Report.State))
	b.collection(len(v.Report.Buckets))
	if b.err != nil {
		return nil, b.err
	}
	for _, bucket := range v.Report.Buckets {
		for _, label := range [...]*string{bucket.SelectedRoute, bucket.SelectedModel} {
			if label != nil {
				b.pointer()
				b.text(*label)
			}
		}
		c := bucket.Counters
		for _, count := range [...]*int64{c.Input, c.Output, c.CacheRead, c.CacheWrite, c.Reasoning} {
			if count != nil {
				b.pointer()
			}
		}
	}
	if b.err != nil {
		return nil, b.err
	}
	payload, err := codec.Encode(v, limits)
	if err != nil {
		return nil, err
	}
	return decodeMaterialized(format.Record{Kind: sessionformat.KindUsage, KindVersion: sessionformat.Version, Payload: payload}, limits)
}
