// Package auditlineage follows the identity broker's lineage records in an
// audit trail. From a gateway call, or from a broker record of a call,
// registration, or delegation, it walks the acting agent's delegation chain
// and creation ancestry up to the root, and reaches the session and its user
// (docs/drafts/agent-identity/audit.md, "Lineage"). It reads audit records
// only, never the broker's live state, from any number of sources in any
// order.
package auditlineage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"reflect"
	"regexp"
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
)

// The subjects the embedded gateway's events name its accepted token and
// call by (audit.md, "Decision, dispatch, and observed outcome").
const (
	subjectGatewayTokenJTI = "gateway_token_jti"
	subjectOperationID     = "operation_id"
)

// event is one audit event as the toolhive-core audit logger writes it, with
// the fields a walk reads.
type event struct {
	AuditID   string            `json:"audit_id"`
	Type      string            `json:"type"`
	Outcome   string            `json:"outcome"`
	Component string            `json:"component"`
	LoggedAt  time.Time         `json:"logged_at"`
	Subjects  map[string]string `json:"subjects"`
	Metadata  struct {
		Extra map[string]any `json:"extra"`
	} `json:"metadata"`
	Data json.RawMessage `json:"data"`
	// Delegation is toolhive-core's delegation chain of the token's act,
	// current actor first.
	Delegation *struct {
		Chain []struct {
			Subject string `json:"sub"`
		} `json:"chain"`
	} `json:"delegation"`
}

// extra returns the event's Metadata.Extra value for key, as text.
func (e *event) extra(key string) string {
	s, _ := e.Metadata.Extra[key].(string)
	return s
}

// broker reports whether the broker recorded e.
func (e *event) broker() bool { return e.Component == ib.ComponentBroker }

// entry is what the index holds for one AuditID.
type entry struct {
	ev *event
	// raw is the decoded line without the logger's time, to tell a repeat
	// of the same record from a different record with the same AuditID.
	raw map[string]any
	// torn reports that the only line with this AuditID is not valid JSON.
	torn bool
	// conflict reports that two different records have this AuditID.
	conflict bool
}

// Index holds audit records by AuditID. Add or Read records from every
// source first, then Trace; the order records arrive in does not matter. An
// Index is not safe for concurrent use.
type Index struct {
	records map[string]*entry
	// superseded maps the AuditID of a rolled-back record to the AuditID of
	// the broker refusal that names it in mecatl.supersedes.
	superseded map[string]string
	// calls indexes successful decisions by gateway token jti and by
	// operation ID; nil until a walk needs it after a change.
	calls *callIndex
}

// NewIndex returns an empty Index.
func NewIndex() *Index {
	return &Index{records: map[string]*entry{}, superseded: map[string]string{}}
}

// maxLine bounds one line Read accepts, far above any audit event.
const maxLine = 16 << 20

// ErrLineTooLong is Read's error for a line longer than it accepts.
var ErrLineTooLong = bufio.ErrTooLong

// Read adds each line r holds, one audit event per line, as Add does. It
// returns an error only when r fails or a line is longer than 16 MiB.
func (x *Index) Read(r io.Reader) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, maxLine)
	for sc.Scan() {
		if line := sc.Bytes(); len(bytes.TrimSpace(line)) != 0 {
			x.Add(line)
		}
	}
	return sc.Err()
}

// auditIDField finds the AuditID of a line that is not valid JSON, such as
// one a failed write tore: the logger writes audit_id near the line's start.
var auditIDField = regexp.MustCompile(`"audit_id"\s*:\s*"([^"\\]+)"`)

// Add adds one audit event. A line that is not valid JSON but names an
// AuditID is kept as a malformed record, unless a valid line has the same
// AuditID, as when the sink wrote the record again after a torn write. A
// line with no AuditID, such as other log output, is ignored. The same
// record added twice, as from overlapping sources, counts once; two
// different records with one AuditID make it malformed.
func (x *Index) Add(line []byte) {
	line = bytes.TrimSpace(line)
	var ev event
	if err := json.Unmarshal(line, &ev); err != nil {
		if m := auditIDField.FindSubmatch(line); m != nil {
			x.put(string(m[1]), &entry{torn: true})
		}
		return
	}
	if ev.AuditID == "" {
		return
	}
	var raw map[string]any
	_ = json.Unmarshal(line, &raw)
	// The logger's time is when the line was written; a record the sink
	// sent again keeps its AuditID and logged_at but not that.
	delete(raw, "time")
	x.put(ev.AuditID, &entry{ev: &ev, raw: raw})
	if s := ev.extra(ib.ExtraSupersedes); s != "" && ev.broker() {
		x.superseded[s] = ev.AuditID
	}
}

// put keeps e for id, as Add describes.
func (x *Index) put(id string, e *entry) {
	x.calls = nil
	old, ok := x.records[id]
	switch {
	case !ok, old.torn && !e.torn:
		x.records[id] = e
	case e.torn, old.conflict:
	case !reflect.DeepEqual(old.raw, e.raw):
		old.conflict = true
	}
}

// Len returns how many AuditIDs the index holds.
func (x *Index) Len() int { return len(x.records) }
