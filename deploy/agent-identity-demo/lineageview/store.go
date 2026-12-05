package main

import (
	"bufio"
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/lineage"
)

// record is one audit event as the toolhive-core audit logger writes it,
// with the fields the viewer shows.
type record struct {
	AuditID   string            `json:"audit_id"`
	Type      string            `json:"type"`
	Outcome   string            `json:"outcome"`
	Component string            `json:"component"`
	LoggedAt  time.Time         `json:"logged_at"`
	Subjects  map[string]string `json:"subjects"`
	Target    map[string]string `json:"target"`
	Metadata  struct {
		Extra map[string]any `json:"extra"`
	} `json:"metadata"`
	Data       json.RawMessage `json:"data"`
	Delegation *struct {
		Chain []struct {
			Subject string `json:"sub"`
		} `json:"chain"`
	} `json:"delegation"`

	// d is Data, as far as it is one of the shapes recData reads.
	d recData
	// bucket is where the record was read from.
	bucket string
	// raw is the line the record was read from.
	raw []byte
}

// party is one side of a delegation.
type party struct {
	Run      string `json:"run"`
	SPIFFEID string `json:"agent_spiffe_id"`
	ActorID  string `json:"agent_actor_id"`
}

// recData is the union of the Data fields the viewer reads, across the
// record types of the broker's audit sink and mecak8s's recorder.
type recData struct {
	SessionID      string `json:"session_id"`
	HostSessionID  string `json:"host_session_id"`
	Code           string `json:"code"`
	Reason         string `json:"reason"`
	Cause          string `json:"cause"`
	Kind           string `json:"kind"`
	Mismatch       string `json:"mismatch"`
	DecisionRecord string `json:"decision_record"`
	Ceiling        string `json:"ceiling"`
	GatewayToken   *struct {
		ID string `json:"jti"`
	} `json:"gateway_token"`
	IDJAG *struct {
		ID string `json:"jti"`
	} `json:"id_jag"`
	ArgumentsSHA256 string `json:"arguments_sha256"`
	Schedule        *struct {
		ScheduleID string `json:"schedule_id"`
	} `json:"schedule"`
	Lineage struct {
		Run                string `json:"run"`
		ParentSPIFFEID     string `json:"parent_spiffe_id"`
		Delegation         string `json:"delegation"`
		DelegationRecord   string `json:"delegation_record"`
		RegistrationRecord string `json:"registration_record"`
		Definition         *struct {
			Name string `json:"name"`
		} `json:"definition"`
		Delegating party `json:"delegating"`
		Receiving  party `json:"receiving"`
	} `json:"lineage"`
}

func (r *record) extra(key string) string {
	s, _ := r.Metadata.Extra[key].(string)
	return s
}

// operation is the record's call: the broker's mecatl.operation_id, or the
// gateway's operation_id subject.
func (r *record) operation() string {
	return cmp.Or(r.extra(ib.ExtraOperationID), r.Subjects[ib.SubjectOperationID])
}

// agent is the acting agent's SPIFFE ID: the subject, or the gateway token's
// actor.
func (r *record) agent() string {
	if a := r.Subjects[ib.SubjectAgentSPIFFEID]; a != "" {
		return a
	}
	if r.Delegation != nil && len(r.Delegation.Chain) > 0 {
		return r.Delegation.Chain[0].Subject
	}
	return ""
}

func (r *record) broker() bool { return r.Component == ib.ComponentBroker }

// store holds every record read so far, in a lineage index for walks and
// as rows for listing. It is safe for concurrent use.
type store struct {
	// source describes where records come from, for the page header.
	source string

	mu       sync.Mutex
	ready    bool
	objects  map[string]bool // bucket + "/" + key
	unparsed int             // objects and lines that are not audit events
	index    *lineage.Index
	records  map[string]*record
	// walked caches the session a walk from a gateway record reached; a
	// record not yet attributed is walked again after the next change.
	walked map[string]string
	// view is derived from records; nil after a change.
	view *view
}

func newStore() *store {
	return &store{objects: map[string]bool{}, index: lineage.NewIndex(), records: map[string]*record{}, walked: map[string]string{}}
}

func (s *store) setReady() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ready = true
}

func (s *store) isReady() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ready
}

func (s *store) seen(bucket, key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.objects[bucket+"/"+key]
}

func (s *store) addUnparsedObject(bucket, key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[bucket+"/"+key] = true
	s.unparsed++
}

// addObject adds the records object key of bucket holds, one per line.
func (s *store) addObject(bucket, key string, body []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[bucket+"/"+key] = true
	s.addLines(bucket, body)
}

// loadFiles reads each file, as if it were an object of a bucket named
// after it.
func (s *store) loadFiles(files []string) error {
	for _, f := range files {
		body, err := readFile(f)
		if err != nil {
			return err
		}
		s.addObject("file:"+filepath.Base(f), f, body)
	}
	return nil
}

func readFile(name string) ([]byte, error) {
	fi, err := os.Stat(name)
	if err != nil {
		return nil, err
	}
	if fi.Size() > maxObject {
		return nil, fmt.Errorf("%s: %w", name, errTooLarge)
	}
	return os.ReadFile(name) // #nosec G304 -- the operator names the audit files to read.
}

// addLines adds each line of body. Lines go to the lineage index as they
// are, which keeps torn and conflicting records as the walk needs them; the
// rows keep the first readable record of each AuditID.
func (s *store) addLines(bucket string, body []byte) {
	sc := bufio.NewScanner(bytes.NewReader(body))
	sc.Buffer(nil, maxObject)
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		s.index.Add(line)
		var r record
		if json.Unmarshal(line, &r) != nil || r.AuditID == "" {
			s.unparsed++
			continue
		}
		if _, ok := s.records[r.AuditID]; ok {
			continue
		}
		_ = json.Unmarshal(r.Data, &r.d) // a Data of another shape leaves d empty
		r.bucket, r.raw = bucket, bytes.Clone(line)
		s.records[r.AuditID] = &r
	}
	s.view = nil
}

// view is what the handlers read, derived from the records.
type view struct {
	// rows are every record's row, newest first.
	rows []row
	// byID are the rows by AuditID, and byOp by operation, oldest first.
	byID map[string]*row
	byOp map[string][]*row
	// sessions are the broker sessions, newest first.
	sessions []sessionRow
	// definitions are definition names by registration record and by agent.
	defByRecord, defByAgent map[string]string
	// parentByAgent is each agent's creation parent, by SPIFFE ID.
	parentByAgent map[string]string
	// sessionByID describes each broker session for the console pages.
	sessionByID map[string]*sessionInfo
}

// current returns the view, building it after a change. The caller holds
// s.mu.
func (s *store) current() *view {
	if s.view != nil {
		return s.view
	}
	v := &view{
		byID: map[string]*row{}, byOp: map[string][]*row{}, defByRecord: map[string]string{}, defByAgent: map[string]string{},
		parentByAgent: map[string]string{},
	}
	recs := slices.Collect(maps.Values(s.records))
	slices.SortFunc(recs, func(a, b *record) int {
		return cmp.Or(b.LoggedAt.Compare(a.LoggedAt), strings.Compare(b.AuditID, a.AuditID))
	})
	// Registrations name the definition; walk oldest first so the latest
	// registration of an agent wins.
	for _, r := range slices.Backward(recs) {
		if r.Type == ib.TypeInstanceRegistered && r.d.Lineage.Definition != nil {
			v.defByRecord[r.AuditID] = r.d.Lineage.Definition.Name
			if a := r.Subjects[ib.SubjectAgentSPIFFEID]; a != "" {
				v.defByAgent[a] = r.d.Lineage.Definition.Name
				if p := r.d.Lineage.ParentSPIFFEID; p != "" {
					v.parentByAgent[a] = p
				}
			}
		}
	}
	hostSessions := map[string]string{}
	for _, r := range slices.Backward(recs) {
		if r.Type == ib.TypeSessionOpen && r.Outcome == string(ib.OutcomeSuccess) && r.d.HostSessionID != "" {
			hostSessions[r.d.HostSessionID] = r.d.SessionID
		}
	}
	v.rows = make([]row, len(recs))
	for i, r := range recs {
		v.rows[i] = s.rowOf(r, v, hostSessions)
		v.byID[r.AuditID] = &v.rows[i]
	}
	for i := len(v.rows) - 1; i >= 0; i-- {
		if op := v.rows[i].OperationID; op != "" {
			v.byOp[op] = append(v.byOp[op], &v.rows[i])
		}
	}
	v.sessions = sessionsOf(recs, v)
	v.sessionByID = sessionInfoOf(recs)
	s.view = v
	return v
}

// sessionOf returns the broker session r belongs to, or "": its own
// session ID, for a broker record; the session of the host session a
// mecak8s record names; or, for a gateway record, the session the lineage
// walk from it reaches.
func (s *store) sessionOf(r *record, hostSessions map[string]string) string {
	switch {
	case r.d.SessionID != "":
		return r.d.SessionID
	case r.Component == ib.ComponentMecak8s && r.Target["type"] == "session":
		return hostSessions[r.Target["name"]]
	case r.broker():
		return ""
	}
	if r.operation() == "" && r.Subjects[ib.SubjectGatewayTokenJTI] == "" {
		return ""
	}
	if id, ok := s.walked[r.AuditID]; ok {
		return id
	}
	t, err := s.index.Trace(lineage.Start{Record: r.AuditID})
	if err != nil || t.Session == nil || t.Session.Stop != nil || t.Session.SessionID == "" {
		return ""
	}
	s.walked[r.AuditID] = t.Session.SessionID
	return t.Session.SessionID
}

// sessionsOf returns the broker sessions the successful opens in recs
// name, newest first, with the count of rows of each.
func sessionsOf(recs []*record, v *view) []sessionRow {
	counts := map[string]int{}
	for _, r := range v.rows {
		if r.SessionID != "" {
			counts[r.SessionID]++
		}
	}
	byID := map[string]*sessionRow{}
	var out []*sessionRow
	// Oldest first: the first open of a session is when it opened; a later
	// open fills what an earlier one did not know, such as a verified user.
	for _, r := range slices.Backward(recs) {
		if r.Type != ib.TypeSessionOpen || r.Outcome != string(ib.OutcomeSuccess) || r.d.SessionID == "" {
			continue
		}
		sr, ok := byID[r.d.SessionID]
		if !ok {
			sr = &sessionRow{SessionID: r.d.SessionID, OpenedAt: timeText(r.LoggedAt), Records: counts[r.d.SessionID]}
			byID[r.d.SessionID] = sr
			out = append(out, sr)
		}
		sr.HostSessionID = cmp.Or(sr.HostSessionID, r.d.HostSessionID)
		sr.UserID = cmp.Or(r.Subjects[ib.SubjectUserID], sr.UserID)
		sr.OwnerID = cmp.Or(r.Subjects[ib.SubjectOwnerID], sr.OwnerID)
	}
	rows := make([]sessionRow, 0, len(out))
	for _, sr := range slices.Backward(out) {
		rows = append(rows, *sr)
	}
	return rows
}

// timeText is the API's time format: RFC 3339, UTC, in milliseconds.
func timeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}
