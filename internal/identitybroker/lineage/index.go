// Package lineage follows the identity broker's lineage records in an
// audit trail. From a gateway call, or from a broker record of a call,
// registration, or delegation, it walks the acting agent's delegation chain
// and creation ancestry up to the root, and reaches the session and its user
// (docs/drafts/agent-identity/audit.md, "Lineage"). It reads audit records
// only, never the broker's live state, from any number of sources in any
// order.
package lineage

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"time"

	ib "github.com/stacklok/mecatl/internal/identitybroker"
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
	// err is why a line that is valid JSON is not an audit event, such as a
	// subject that is not text; ev is nil then.
	err error
	// line is the line of a torn record or of one that is not an audit
	// event, which unreadable searches.
	line []byte
	// conflict reports that two different records have this AuditID, and
	// alts holds the text of each version after the first, so a search of
	// the conflicting versions does not depend on which arrived first.
	conflict bool
	alts     [][]byte
}

// Index holds audit records by AuditID. Add or Read records from every
// source first, then Trace; the order records arrive in does not matter. An
// Index is not safe for concurrent use.
type Index struct {
	records map[string]*entry
	// superseded maps the AuditID of a rolled-back record to the AuditID of
	// the broker refusal that names it in mecatl.supersedes; nil until a
	// walk needs it after a change.
	superseded map[string]string
	// calls indexes successful decisions by gateway token jti and by
	// operation ID; nil until a walk needs it after a change.
	calls *callIndex
}

// NewIndex returns an empty Index.
func NewIndex() *Index {
	return &Index{records: map[string]*entry{}}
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
	n := 0
	for sc.Scan() {
		n++
		if line := sc.Bytes(); len(bytes.TrimSpace(line)) != 0 {
			x.Add(line)
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, ErrLineTooLong) {
			return fmt.Errorf("line %d: %w: a line can hold at most 16 MiB", n+1, err)
		}
		return fmt.Errorf("after line %d: %w", n, err)
	}
	return nil
}

// auditIDField finds the AuditID of a line that is not valid JSON, such as
// one a failed write tore: the logger writes audit_id near the line's start.
var auditIDField = regexp.MustCompile(`"audit_id"\s*:\s*"([^"\\]+)"`)

// Add adds one audit event. A line that is not valid JSON but names an
// AuditID is kept as a torn record, unless a valid line has the same
// AuditID, as when the sink wrote the record again after a torn write. A
// line that is valid JSON with an AuditID but not an audit event is kept as
// a malformed record. A line with no AuditID, such as other log output, is
// ignored. The same record added twice, as from overlapping sources, counts
// once; two different records with one AuditID make it malformed.
//
// A writer that restarts after a torn write appends its next record to the
// fragment, on the same line; that record is read as its own.
func (x *Index) Add(line []byte) {
	line = bytes.TrimSpace(line)
	if !json.Valid(line) {
		if i := appendedRecord(line); i > 0 {
			x.addTorn(line[:i])
			x.Add(line[i:])
			return
		}
		x.addTorn(line)
		return
	}
	var raw map[string]any
	if json.Unmarshal(line, &raw) != nil {
		return // valid JSON, but not an object
	}
	id, _ := raw["audit_id"].(string)
	if id == "" {
		return
	}
	// The logger's time is when the line was written; a record the sink
	// sent again keeps its AuditID and logged_at but not that.
	delete(raw, "time")
	var ev event
	if err := json.Unmarshal(line, &ev); err != nil {
		x.put(id, &entry{raw: raw, err: err, line: bytes.Clone(line)})
		return
	}
	x.put(id, &entry{ev: &ev, raw: raw})
}

// addTorn keeps line, which is not valid JSON, as a torn record when it
// names an AuditID.
func (x *Index) addTorn(line []byte) {
	if m := auditIDField.FindSubmatch(line); m != nil {
		x.put(string(m[1]), &entry{torn: true, line: bytes.Clone(line)})
	}
}

// recordStarts are how a record's line starts: the audit logger writes the
// time first, and audit_id first without it.
var recordStarts = [][]byte{[]byte(`{"time":`), []byte(`{"audit_id":`)}

// appendedRecord returns where in line, which is not valid JSON, a whole
// record with an AuditID starts after a torn fragment, or 0. A writer
// appends at most one record to a fragment, and a record holds no start
// of another outside its strings, where quotes are escaped, so only the
// last start of each form is tried: at most two checks per line.
func appendedRecord(line []byte) int {
	var starts []int
	for _, start := range recordStarts {
		if i := bytes.LastIndex(line, start); i > 0 {
			starts = append(starts, i)
		}
	}
	slices.Sort(starts)
	for _, i := range slices.Backward(starts) {
		var head struct {
			AuditID string `json:"audit_id"`
		}
		if json.Valid(line[i:]) && json.Unmarshal(line[i:], &head) == nil && head.AuditID != "" {
			return i
		}
	}
	return 0
}

// put keeps e for id, as Add describes.
func (x *Index) put(id string, e *entry) {
	x.calls, x.superseded = nil, nil
	old, ok := x.records[id]
	switch {
	case !ok, old.torn && !e.torn:
		x.records[id] = e
	case e.torn, reflect.DeepEqual(old.raw, e.raw):
	default:
		old.conflict = true
		old.alts = append(old.alts, e.text())
	}
}

// text returns e's line, or its decoded line written again.
func (e *entry) text() []byte {
	if e.line != nil {
		return e.line
	}
	b, _ := json.Marshal(e.raw)
	return b
}

// rolledBack returns the AuditID of the broker refusal that rolled record
// id back, or "". Only a readable broker refusal rolls a record back: the
// broker names a record in mecatl.supersedes only from a refusal that
// follows it. Of two such refusals, the first by AuditID is returned.
func (x *Index) rolledBack(id string) string {
	if x.superseded == nil {
		x.superseded = map[string]string{}
		for rid, e := range x.records {
			if e.ev == nil || e.conflict || !e.ev.broker() || e.ev.Outcome == string(ib.OutcomeSuccess) {
				continue
			}
			if s := e.ev.extra(ib.ExtraSupersedes); s != "" {
				if old, ok := x.superseded[s]; !ok || rid < old {
					x.superseded[s] = rid
				}
			}
		}
	}
	return x.superseded[id]
}

// unreadable returns, in AuditID order, the records a walk cannot read that
// may be of type typ and name each of values, as far as their text shows:
// torn lines, lines that are not audit events, AuditIDs two different
// records share (any version), and successful broker records of type typ
// whose data does not parse. Rolled-back records are left out. A walk
// looking for such a record cannot tell whether one of these is it.
func (x *Index) unreadable(typ string, values ...string) []string {
	typeField := regexp.MustCompile(`"type"\s*:\s*"` + regexp.QuoteMeta(typ) + `"`)
	var ids []string
	for id, e := range x.records {
		var texts [][]byte
		switch {
		case x.rolledBack(id) != "":
			continue
		case e.conflict:
			texts = append([][]byte{e.text()}, e.alts...)
		case e.ev == nil:
			texts = [][]byte{e.line}
		case e.ev.broker() && e.ev.Type == typ && e.ev.Outcome == string(ib.OutcomeSuccess) && x.unreadableStop(id, typ) != nil:
			texts = [][]byte{e.text()}
		default:
			continue
		}
		for _, text := range texts {
			named := typeField.Match(text)
			for _, v := range values {
				named = named && bytes.Contains(text, []byte(`"`+v+`"`))
			}
			if named {
				ids = append(ids, id)
				break
			}
		}
	}
	slices.Sort(ids)
	return ids
}

// Len returns how many AuditIDs the index holds.
func (x *Index) Len() int { return len(x.records) }
