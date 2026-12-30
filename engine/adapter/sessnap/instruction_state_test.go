package sessnap

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/session"
)

func instructionSession(t *testing.T) *session.Session {
	t.Helper()
	return session.New("instr", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "v1"}, session.Limits{}, time.Unix(0, 0))
}

func assembledInitialContext() session.InitialContext {
	return session.InitialContext{
		Fragments: []session.InitialContextFragment{
			{
				Text: "<project-instructions>root</project-instructions>",
				Meta: session.InstructionMeta{InstructionKey: session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}, File: "AGENTS.md", Bytes: 4, Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject},
			},
			{Text: "soul", Meta: session.InstructionMeta{Provenance: session.InstructionProvenanceSoul, TrustTier: session.InstructionTrustTierUser}},
		},
		ProjectAdmitted: true,
		Assembled:       true,
	}
}

func discoverySnapshot() session.InstructionSnapshot {
	return session.InstructionSnapshot{
		VisitedScopes: map[session.ExecPath]struct{}{"web": {}, ".": {}, "engine": {}},
		Entries: map[session.InstructionKey]session.InstructionEntry{
			{SourceID: "ws", Directory: "engine", Scope: "engine"}: {File: "engine/AGENTS.md", Bytes: 6, Partial: true, Examined: true},
			{SourceID: "ws", Directory: ".", Scope: "."}:           {File: "AGENTS.md", Bytes: 4, Examined: true},
			{SourceID: "alt", Directory: "web", Scope: "web"}:      {Examined: true},
			{SourceID: "ws", Directory: "broken", Scope: "broken"}: {Unavailable: true, Examined: true},
		},
		DiscoveryExhausted: true,
		ReplaceWinner:      "ws",
	}
}

func TestInstructionStateRoundTripIsDeterministic(t *testing.T) {
	s := instructionSession(t)
	s.RestoreInitialContext(assembledInitialContext())
	s.ReplaceInstructionSnapshot(discoverySnapshot())

	first, err := Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		again, err := Marshal(s)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(first, again) {
			t.Fatalf("non-deterministic encoding:\n%s\n%s", first, again)
		}
	}
	var wire struct {
		State struct {
			VisitedScopes []string `json:"visited_scopes"`
			Entries       []struct {
				SourceID  string `json:"source_id"`
				Directory string `json:"directory"`
			} `json:"entries"`
		} `json:"instruction_state"`
	}
	if err := json.Unmarshal(first, &wire); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(wire.State.VisitedScopes, ","); got != ".,engine,web" {
		t.Fatalf("visited_scopes = %q, want sorted", got)
	}
	var order []string
	for _, e := range wire.State.Entries {
		order = append(order, e.SourceID+":"+e.Directory)
	}
	if got := strings.Join(order, ","); got != "alt:web,ws:.,ws:engine" {
		t.Fatalf("entries = %q, want sorted without the unavailable entry", got)
	}
	if bytes.Contains(first, []byte("unavailable")) || bytes.Contains(first, []byte(`"broken"`)) {
		t.Fatalf("unavailable entry persisted: %s", first)
	}

	restored, err := Unmarshal(first)
	if err != nil {
		t.Fatal(err)
	}
	ic := restored.InitialContext()
	want := assembledInitialContext()
	if !ic.EqualContent(want) || !ic.Assembled || !ic.ProjectAdmitted || ic.Fragments[0].Meta != want.Fragments[0].Meta || !ic.Fragments[0].HasGuidance() {
		t.Fatalf("InitialContext = %+v", ic)
	}
	snap := restored.InstructionSnapshot()
	wantSnap := discoverySnapshot()
	delete(wantSnap.Entries, session.InstructionKey{SourceID: "ws", Directory: "broken", Scope: "broken"})
	if len(snap.Entries) != len(wantSnap.Entries) || len(snap.VisitedScopes) != 3 || !snap.DiscoveryExhausted || snap.ReplaceWinner != "ws" {
		t.Fatalf("snapshot = %+v", snap)
	}
	for key, entry := range wantSnap.Entries {
		if snap.Entries[key] != entry {
			t.Fatalf("entry %+v = %+v, want %+v", key, snap.Entries[key], entry)
		}
	}
	again, err := Marshal(restored)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(first, again) {
		t.Fatalf("restore/marshal not stable:\n%s\n%s", first, again)
	}

	// ReloadPending round-trips on an assembled prefix and keeps root entries.
	pendingIC := assembledInitialContext()
	pendingIC.ReloadPending = true
	s.RestoreInitialContext(pendingIC)
	pendingWire, err := Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	pendingRestored, err := Unmarshal(pendingWire)
	if err != nil {
		t.Fatal(err)
	}
	if got := pendingRestored.InitialContext(); !got.Assembled || !got.ReloadPending || !got.EqualContent(pendingIC) {
		t.Fatalf("pending InitialContext = %+v", got)
	}
	if _, ok := pendingRestored.InstructionSnapshot().Entries[session.InstructionKey{SourceID: "ws", Directory: ".", Scope: "."}]; !ok {
		t.Fatalf("root entry dropped while Assembled && ReloadPending: %+v", pendingRestored.InstructionSnapshot().Entries)
	}
}

func TestEmptyInstructionStateIsOmitted(t *testing.T) {
	wire, err := Marshal(instructionSession(t))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(wire, []byte("initial_context")) || bytes.Contains(wire, []byte("instruction_state")) {
		t.Fatalf("empty instruction state serialized: %s", wire)
	}
	s := instructionSession(t)
	s.ReplaceInstructionSnapshot(session.InstructionSnapshot{Entries: map[session.InstructionKey]session.InstructionEntry{
		{SourceID: "ws", Directory: "x", Scope: "x"}: {Unavailable: true},
	}})
	if wire, err = Marshal(s); err != nil || bytes.Contains(wire, []byte("instruction_state")) {
		t.Fatalf("unavailable-only state serialized: err=%v %s", err, wire)
	}
}

// snapshotWith returns a valid serialized session with the raw instruction
// fields spliced in.
func snapshotWith(t *testing.T, initialContext, instructionState string) []byte {
	t.Helper()
	wire, err := Marshal(instructionSession(t))
	if err != nil {
		t.Fatal(err)
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(wire, &fields); err != nil {
		t.Fatal(err)
	}
	if initialContext != "" {
		fields["initial_context"] = json.RawMessage(initialContext)
	}
	if instructionState != "" {
		fields["instruction_state"] = json.RawMessage(instructionState)
	}
	out, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestLegacySnapshotRestoresUnassembledAndDropsOrphanedRootEntries(t *testing.T) {
	state := `{"visited_scopes":[".","engine"],"entries":[` +
		`{"source_id":"ws","directory":".","scope":".","file":"AGENTS.md","bytes":4,"examined":true},` +
		`{"source_id":"ws","directory":"engine","scope":"engine","bytes":6,"examined":true}]}`
	for name, initial := range map[string]string{
		"absent":                     "",
		"unassembled":                `{"fragments":[{"text":"root","meta":{"provenance":"project","trust_tier":"project"}}],"project_admitted":true}`,
		"unassembled_reload_pending": `{"fragments":[{"text":"root","meta":{"provenance":"project","trust_tier":"project"}}],"project_admitted":true,"reload_pending":true}`,
	} {
		t.Run(name, func(t *testing.T) {
			restored, err := Unmarshal(snapshotWith(t, initial, state))
			if err != nil {
				t.Fatal(err)
			}
			if ic := restored.InitialContext(); ic.Assembled || ic.ReloadPending {
				t.Fatalf("legacy/unassembled snapshot restored assembled or reload-pending: %+v", ic)
			}
			snap := restored.InstructionSnapshot()
			if len(snap.Entries) != 1 {
				t.Fatalf("entries = %+v, want only the nested entry", snap.Entries)
			}
			if _, ok := snap.Entries[session.InstructionKey{SourceID: "ws", Directory: "engine", Scope: "engine"}]; !ok {
				t.Fatalf("nested entry lost: %+v", snap.Entries)
			}
		})
	}
	restored, err := Unmarshal(snapshotWith(t, "", ""))
	if err != nil {
		t.Fatal(err)
	}
	if ic := restored.InitialContext(); ic.Assembled || ic.Fragments != nil {
		t.Fatalf("legacy InitialContext = %+v", ic)
	}
}

func TestTamperedInstructionStateFailsClosed(t *testing.T) {
	initial := `{"assembled":true,"project_admitted":false,"fragments":[` +
		`{"text":"a","meta":{"provenance":"root","trust_tier":"operator"}},` +
		`{"text":"b","meta":{"provenance":"project","trust_tier":"project"}},` +
		`{"text":"c","meta":{"provenance":"driver","trust_tier":"user"}}]}`
	state := `{"visited_scopes":["engine","/abs","../up","a/../b","","nul\u0000x","a//b"],"discovery_exhausted":false,"replace_winner":"ws","entries":[` +
		`{"source_id":"ws","directory":"ok","scope":"ok","file":"ok/AGENTS.md","bytes":5,"examined":true},` +
		`{"source_id":"ws","directory":"neg","scope":"neg","bytes":-1,"examined":true},` +
		`{"source_id":"ws","directory":"/abs","scope":"abs","examined":true},` +
		`{"source_id":"ws","directory":"dir","scope":"../escape","examined":true},` +
		`{"source_id":"ws","directory":"dir","scope":"dir","file":"/etc/passwd","examined":true},` +
		`{"source_id":"ws","directory":"","scope":"empty","examined":true},` +
		`{"source_id":"ws","directory":"gone","scope":"gone","unavailable":true,"examined":true},` +
		`{"source_id":"ws","directory":"huge","scope":"huge","bytes":9223372036854775807,"examined":true},` +
		`{"source_id":"ws","directory":"after","scope":"after","bytes":7,"examined":true}]}`
	restored, err := Unmarshal(snapshotWith(t, initial, state))
	if err != nil {
		t.Fatal(err)
	}
	ic := restored.InitialContext()
	if len(ic.Fragments) != 3 || !ic.Assembled {
		t.Fatalf("fragments = %+v", ic.Fragments)
	}
	if f := ic.Fragments[0]; f.Meta.TrustTier != session.InstructionTrustTierUnknown || f.Meta.Provenance != session.InstructionProvenanceUnknown {
		t.Fatalf("unrecognized vocabulary not normalized: %+v", f)
	}
	if f := ic.Fragments[1]; f.Meta.Provenance != session.InstructionProvenanceProject || f.Meta.TrustTier != session.InstructionTrustTierProject {
		t.Fatalf("recognized vocabulary altered: %+v", f)
	}
	if f := ic.Fragments[2]; f.Meta.Provenance != session.InstructionProvenanceUnknown || f.Meta.TrustTier != session.InstructionTrustTierUser {
		t.Fatalf("harness tier label must normalize to unknown provenance: %+v", f)
	}

	snap := restored.InstructionSnapshot()
	if len(snap.VisitedScopes) != 1 {
		t.Fatalf("visited scopes = %v, want only engine", snap.VisitedScopes)
	}
	if _, ok := snap.VisitedScopes["engine"]; !ok {
		t.Fatalf("visited scopes = %v", snap.VisitedScopes)
	}
	want := map[session.InstructionKey]int{
		{SourceID: "ws", Directory: "ok", Scope: "ok"}:       5,
		{SourceID: "ws", Directory: "after", Scope: "after"}: 7,
	}
	if len(snap.Entries) != len(want) {
		t.Fatalf("entries = %+v, want %v", snap.Entries, want)
	}
	for key, wantBytes := range want {
		if entry, ok := snap.Entries[key]; !ok || entry.Bytes != wantBytes || entry.Unavailable {
			t.Fatalf("entry %+v = %+v (present %v)", key, entry, ok)
		}
	}
	if !snap.DiscoveryExhausted {
		t.Fatal("over-budget Bytes must mark discovery exhausted")
	}
	if snap.ReplaceWinner != "ws" {
		t.Fatalf("ReplaceWinner = %q", snap.ReplaceWinner)
	}
}

func TestFromDTONormalizesMessageInstructionVocabulary(t *testing.T) {
	raw := `{"role":"user","text":"x","instruction":{"provenance":"bogus","trust_tier":"operator"}}`
	var dto messageDTO
	if err := json.Unmarshal([]byte(raw), &dto); err != nil {
		t.Fatal(err)
	}
	got := fromDTO(dto).Instruction
	if got == nil || got.Provenance != session.InstructionProvenanceUnknown || got.TrustTier != session.InstructionTrustTierUnknown {
		t.Fatalf("instruction = %+v, want unknown provenance and tier", got)
	}
	if dto.Instruction.Provenance != "bogus" {
		t.Fatalf("fromDTO mutated its input: %+v", dto.Instruction)
	}
	valid := messageDTO{Instruction: &session.InstructionMeta{Provenance: session.InstructionProvenanceProject, TrustTier: session.InstructionTrustTierProject}}
	if got := fromDTO(valid).Instruction; *got != *valid.Instruction {
		t.Fatalf("recognized vocabulary altered: %+v", got)
	}
}

func TestNegativeInstructionBytesMarksDiscoveryExhausted(t *testing.T) {
	state := `{"entries":[{"source_id":"ws","directory":"neg","scope":"neg","bytes":-1,"examined":true}]}`
	restored, err := Unmarshal(snapshotWith(t, "", state))
	if err != nil {
		t.Fatal(err)
	}
	snap := restored.InstructionSnapshot()
	if len(snap.Entries) != 0 {
		t.Fatalf("entries = %+v, want negative entry dropped", snap.Entries)
	}
	if !snap.DiscoveryExhausted {
		t.Fatal("negative Bytes must mark discovery exhausted")
	}
}

func TestInstructionBytesSumOverLimitMarksDiscoveryExhausted(t *testing.T) {
	const each = 10 << 20
	if each > maxPersistedInstructionBytes || 2*each <= maxPersistedInstructionBytes {
		t.Fatalf("fixture sizes do not straddle the limit %d", maxPersistedInstructionBytes)
	}
	state := `{"entries":[` +
		`{"source_id":"ws","directory":"a","scope":"a","bytes":10485760,"examined":true},` +
		`{"source_id":"ws","directory":"b","scope":"b","bytes":10485760,"examined":true}]}`
	restored, err := Unmarshal(snapshotWith(t, "", state))
	if err != nil {
		t.Fatal(err)
	}
	snap := restored.InstructionSnapshot()
	if len(snap.Entries) != 1 {
		t.Fatalf("entries = %+v, want only the first", snap.Entries)
	}
	if e, ok := snap.Entries[session.InstructionKey{SourceID: "ws", Directory: "a", Scope: "a"}]; !ok || e.Bytes != each {
		t.Fatalf("first entry = %+v (present %v)", e, ok)
	}
	if !snap.DiscoveryExhausted {
		t.Fatal("over-limit total must mark discovery exhausted")
	}
}
