package lineage

import (
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// The Data a walk reads of each broker record type, version 1, as the audit
// sink writes it. A stand-in mark is a pointer, because the sink always
// writes it: a record that leaves it out is malformed, never read as false.

type registrationData struct {
	Version   string `json:"version"`
	SessionID string `json:"session_id"`
	Lineage   struct {
		Provenance string `json:"provenance"`
		Definition *struct {
			Source   string `json:"source"`
			Name     string `json:"name"`
			Revision string `json:"revision"`
		} `json:"definition"`
		SessionRecord  string `json:"session_record"`
		HostSessionID  string `json:"host_session_id"`
		Parent         string `json:"parent_spiffe_id"`
		ParentRecord   string `json:"parent_record"`
		StandInParent  *bool  `json:"stand_in_parent"`
		PreviousRecord string `json:"previous_record"`
	} `json:"lineage"`
}

type delegationParty struct {
	Run          string `json:"run"`
	SPIFFEID     string `json:"agent_spiffe_id"`
	Registration string `json:"registration_record"`
}

type delegationData struct {
	Version string `json:"version"`
	Lineage struct {
		Provenance             string          `json:"provenance"`
		Delegation             string          `json:"delegation"`
		Delegating             delegationParty `json:"delegating"`
		StandInDelegatingRun   *bool           `json:"stand_in_delegating_run"`
		Receiving              delegationParty `json:"receiving"`
		ParentDelegationRecord string          `json:"parent_delegation_record"`
		PreviousRecord         string          `json:"previous_record"`
	} `json:"lineage"`
}

// callLineage is Data.lineage of a per-call record.
type callLineage struct {
	Run                string `json:"run"`
	Delegation         string `json:"delegation"`
	DelegationRecord   string `json:"delegation_record"`
	RegistrationRecord string `json:"registration_record"`
}

// callData is the Data a walk reads of an ID-JAG, decision, dispatch, or
// observed outcome record.
type callData struct {
	Version      string      `json:"version"`
	Lineage      callLineage `json:"lineage"`
	GatewayToken *struct {
		ID string `json:"jti"`
	} `json:"gateway_token"`
}

type sessionOpenData struct {
	Version   string `json:"version"`
	SessionID string `json:"session_id"`
	// Schedule is the schedule the open opened the session from; nil for
	// a session opened for a user.
	Schedule *struct {
		ScheduleID  string `json:"schedule_id"`
		Setup       bool   `json:"setup"`
		GrantRecord string `json:"grant_record"`
	} `json:"schedule"`
}

// scheduleSetupData is the Data a walk reads of a schedule's setup or
// renewal record.
type scheduleSetupData struct {
	Version        string `json:"version"`
	ScheduleID     string `json:"schedule_id"`
	Renewal        bool   `json:"renewal"`
	ReplacedRecord string `json:"replaced_record"`
}

// scheduleRunReportData is the Data a walk reads of a scheduled run's
// report, which names its session's open as a registration does.
type scheduleRunReportData struct {
	Version       string `json:"version"`
	SessionID     string `json:"session_id"`
	HostSessionID string `json:"host_session_id"`
	SessionRecord string `json:"session_record"`
}

// callTypes are the record types whose Data carries a call's lineage.
var callTypes = []string{ib.TypeIDJAG, ib.TypeToolDecision, ib.TypeToolDispatch, ib.TypeToolOutcome}

// decode reads ev's Data into v, which must be version 1 of ev's type.
func decode(ev *event, v any) error {
	var head struct {
		Version string `json:"version"`
	}
	if err := json.Unmarshal(ev.Data, &head); err != nil {
		return fmt.Errorf("its data does not parse: %w", err)
	}
	if want := ev.Type + "/1"; head.Version != want {
		return fmt.Errorf("its data is version %q, not %q", head.Version, want)
	}
	if err := json.Unmarshal(ev.Data, v); err != nil {
		return fmt.Errorf("its data does not parse: %w", err)
	}
	return nil
}

// lookup returns the broker's successful record id of type typ, or where
// and why a walk following a reference to it stops: no record has id, it
// was rolled back, or it is not a readable successful record of that type.
// References name only accepted records, so a refusal there is malformed.
func (x *Index) lookup(id, typ string) (*event, *Stop) {
	e, ok := x.records[id]
	switch {
	case !ok:
		return nil, &Stop{Record: id, Reason: ReasonUnresolved, Detail: "no record has this AuditID"}
	case x.rolledBack(id) != "":
		return nil, &Stop{Record: id, Reason: ReasonUnresolved, Detail: "record " + x.rolledBack(id) + " rolled it back"}
	case e.torn:
		return nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: "the record is not valid JSON"}
	case e.conflict:
		return nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: "two different records have this AuditID"}
	case e.err != nil:
		return nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: notAnEvent(e.err)}
	case !e.ev.broker() || e.ev.Type != typ:
		return nil, &Stop{Record: id, Reason: ReasonMalformed,
			Detail: fmt.Sprintf("the record is a %q record from %q, not a broker %q record", e.ev.Type, e.ev.Component, typ)}
	case e.ev.Outcome != string(ib.OutcomeSuccess):
		return nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: fmt.Sprintf("the record's outcome is %q, not success", e.ev.Outcome)}
	}
	return e.ev, nil
}

// unreadableStop returns where and why a walk cannot read record id as a
// successful broker record of type typ, data included; nil when it can.
func (x *Index) unreadableStop(id, typ string) *Stop {
	switch typ {
	case ib.TypeInstanceRegistered:
		_, _, stop := x.registration(id)
		return stop
	case ib.TypeDelegation:
		_, _, stop := x.delegation(id)
		return stop
	}
	ev, stop := x.lookup(id, typ)
	if stop != nil {
		return stop
	}
	var d callData
	if err := decode(ev, &d); err != nil {
		return &Stop{Record: id, Reason: ReasonMalformed, Detail: err.Error()}
	}
	return nil
}

// notAnEvent is the detail of a record that is valid JSON but not an audit
// event, for decode error err.
func notAnEvent(err error) string {
	return "the record is JSON but not an audit event: " + err.Error()
}

// registration returns registration record id and its Data.
func (x *Index) registration(id string) (*event, *registrationData, *Stop) {
	ev, stop := x.lookup(id, ib.TypeInstanceRegistered)
	if stop != nil {
		return nil, nil, stop
	}
	var d registrationData
	if err := decode(ev, &d); err != nil {
		return nil, nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: err.Error()}
	}
	if d.Lineage.StandInParent == nil {
		return nil, nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: "the record has no stand_in_parent mark"}
	}
	return ev, &d, nil
}

// delegation returns delegation record id and its Data.
func (x *Index) delegation(id string) (*event, *delegationData, *Stop) {
	ev, stop := x.lookup(id, ib.TypeDelegation)
	if stop != nil {
		return nil, nil, stop
	}
	var d delegationData
	if err := decode(ev, &d); err != nil {
		return nil, nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: err.Error()}
	}
	if d.Lineage.StandInDelegatingRun == nil {
		return nil, nil, &Stop{Record: id, Reason: ReasonMalformed, Detail: "the record has no stand_in_delegating_run mark"}
	}
	return ev, &d, nil
}

// callIndex is the successful, not rolled-back decisions, by gateway token
// jti and by operation ID.
type callIndex struct {
	byToken     map[string][]*event
	byOperation map[string][]*event
}

// decisions returns the call index, building it after a change.
func (x *Index) decisions() *callIndex {
	if x.calls != nil {
		return x.calls
	}
	c := &callIndex{byToken: map[string][]*event{}, byOperation: map[string][]*event{}}
	for id, e := range x.records {
		if e.ev == nil || e.ev.Type != ib.TypeToolDecision {
			continue
		}
		if _, stop := x.lookup(id, ib.TypeToolDecision); stop != nil {
			continue
		}
		var d callData
		if decode(e.ev, &d) != nil {
			continue
		}
		if d.GatewayToken != nil && d.GatewayToken.ID != "" {
			c.byToken[d.GatewayToken.ID] = append(c.byToken[d.GatewayToken.ID], e.ev)
		}
		if op := e.ev.extra(ib.ExtraOperationID); op != "" {
			c.byOperation[op] = append(c.byOperation[op], e.ev)
		}
	}
	for _, m := range []map[string][]*event{c.byToken, c.byOperation} {
		for _, evs := range m {
			slices.SortFunc(evs, byTime)
		}
	}
	x.calls = c
	return c
}

// byTime orders events by LoggedAt, then AuditID.
func byTime(a, b *event) int {
	return cmp.Or(a.LoggedAt.Compare(b.LoggedAt), strings.Compare(a.AuditID, b.AuditID))
}
