package server

import (
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
)

// digestTestSpec is a stored schedule with every field set.
func digestTestSpec() port.ScheduleSpec {
	return port.ScheduleSpec{
		Name:   "nightly",
		Prompt: "summarize the open issues",
		Parts: []session.Content{
			{Kind: session.MediaImage, MIMEType: "image/png", Data: []byte{0x89, 'P', 'N', 'G'}},
			{Kind: session.MediaAudio, MIMEType: "audio/wav", URL: "https://example.com/a.wav"},
		},
		Trigger:           port.TriggerSpec{Cron: "0 3 * * *"},
		Selector:          port.ScheduleProviderSelector{ProviderID: "anthropic", ModelID: "claude"},
		Profile:           "",
		EnvironmentRef:    session.EnvironmentRef{Kind: session.EnvKindMem, ID: "env-1", Revision: "r1"},
		PlacementScope:    "scope-1",
		PlacementOwned:    true,
		Mode:              session.ModePlan,
		Limits:            session.Limits{MaxTurns: 7, MaxToolCalls: 30, MaxConsecutiveFailures: 3},
		Mutating:          false,
		MaxFires:          10,
		Misfire:           port.MisfireSkip,
		Singleton:         true,
		Timezone:          "Europe/London",
		CreatedAt:         time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC),
		OneShotRetry:      false,
		OneShotMaxRetries: 0,
		CarryContext:      true,
		OriginSessionID:   "origin-1",
		Owner:             &session.Principal{Issuer: "https://login.example.com", Subject: "alice"},
		FireTimeout:       time.Minute,
		Setup:             port.ScheduleSetup{Horizon: time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC), DigestVersion: "1", Digest: "x"},
	}
}

// digestFieldCase classifies stored fields for the digest tests: fields names
// each one as "Type.Field", and change alters a stored spec to show the
// classification holds. A case with no fields only shows that a change which
// looks like a difference is not one (or the reverse); a case with no change
// is a classification only.
type digestFieldCase struct {
	name   string
	fields []string
	change func(*port.ScheduleSpec)
}

// digestCoveredCases are the stored fields version 1 covers. A field of a
// nested type is listed once the field that holds it is covered.
var digestCoveredCases = []digestFieldCase{
	{"prompt", []string{"ScheduleSpec.Prompt"}, func(s *port.ScheduleSpec) { s.Prompt += "!" }},
	{"parts", []string{"ScheduleSpec.Parts"}, func(s *port.ScheduleSpec) { s.Parts = append(s.Parts, session.Content{Text: "more"}) }},
	{"part data", []string{"Content.Data"}, func(s *port.ScheduleSpec) { s.Parts[0].Data = []byte("other") }},
	{"part URL", []string{"Content.URL"}, func(s *port.ScheduleSpec) { s.Parts[1].URL = "https://example.com/b.wav" }},
	{"part MIME type", []string{"Content.MIMEType"}, func(s *port.ScheduleSpec) { s.Parts[0].MIMEType = "image/jpeg" }},
	{"parts dropped", nil, func(s *port.ScheduleSpec) { s.Parts = nil }},
	{"part kind", []string{"Content.Kind"}, func(s *port.ScheduleSpec) { s.Parts[0].Kind = session.MediaAudio }},
	{"part block kind", []string{"Content.BlockKind"}, func(s *port.ScheduleSpec) { s.Parts[0].BlockKind = session.BlockImage }},
	{"part text", []string{"Content.Text"}, func(s *port.ScheduleSpec) { s.Parts[0].Text = "alt" }},
	{"part name", []string{"Content.Name"}, func(s *port.ScheduleSpec) { s.Parts[0].Name = "n" }},
	{"part title", []string{"Content.Title"}, func(s *port.ScheduleSpec) { s.Parts[0].Title = "t" }},
	{"part description", []string{"Content.Description"}, func(s *port.ScheduleSpec) { s.Parts[0].Description = "d" }},
	{"part size", []string{"Content.Size"}, func(s *port.ScheduleSpec) { s.Parts[0].Size = 9 }},
	{"part audience set", []string{"Content.Audience"}, func(s *port.ScheduleSpec) { s.Parts[0].Audience = []string{"user"} }},
	{"part priority", []string{"Content.Priority"}, func(s *port.ScheduleSpec) { s.Parts[0].Priority = 0.5 }},
	{"part last modified", []string{"Content.LastModified"}, func(s *port.ScheduleSpec) { s.Parts[0].LastModified = "2026-01-01T00:00:00Z" }},
	{"mode", []string{"ScheduleSpec.Mode"}, func(s *port.ScheduleSpec) { s.Mode = session.ModeDefault }},
	{"mode left unset", nil, func(s *port.ScheduleSpec) { s.Mode = "" }},
	{"mutating", []string{"ScheduleSpec.Mutating"}, func(s *port.ScheduleSpec) { s.Mutating = true }},
	{"carry context", []string{"ScheduleSpec.CarryContext"}, func(s *port.ScheduleSpec) { s.CarryContext = false }},
	{"selector", []string{"ScheduleSpec.Selector"}, nil},
	{"provider", []string{"ScheduleProviderSelector.ProviderID"}, func(s *port.ScheduleSpec) { s.Selector.ProviderID = "openai" }},
	{"model", []string{"ScheduleProviderSelector.ModelID"}, func(s *port.ScheduleSpec) { s.Selector.ModelID = "" }},
	{"limits", []string{"ScheduleSpec.Limits"}, nil},
	{"max turns", []string{"Limits.MaxTurns"}, func(s *port.ScheduleSpec) { s.Limits.MaxTurns++ }},
	{"max tool calls", []string{"Limits.MaxToolCalls"}, func(s *port.ScheduleSpec) { s.Limits.MaxToolCalls = 0 }},
	{"max failures", []string{"Limits.MaxConsecutiveFailures"}, func(s *port.ScheduleSpec) { s.Limits.MaxConsecutiveFailures++ }},
	{"profile", []string{"ScheduleSpec.Profile"}, func(s *port.ScheduleSpec) { s.Profile = string(ProfileNoFS) }},
	{"environment", []string{"ScheduleSpec.EnvironmentRef"}, nil},
	{"environment kind", []string{"EnvironmentRef.Kind"}, func(s *port.ScheduleSpec) { s.EnvironmentRef.Kind = session.EnvKindLocal }},
	{"environment ID", []string{"EnvironmentRef.ID"}, func(s *port.ScheduleSpec) { s.EnvironmentRef.ID = "env-2" }},
	{"environment rev", []string{"EnvironmentRef.Revision"}, func(s *port.ScheduleSpec) { s.EnvironmentRef.Revision = "r2" }},
	{"placement scope", []string{"ScheduleSpec.PlacementScope"}, func(s *port.ScheduleSpec) { s.PlacementScope = "scope-2" }},
}

// digestExcludedCases are the stored fields version 1 leaves out, with the
// changes that must not alter the digest.
var digestExcludedCases = []digestFieldCase{
	{"name", []string{"ScheduleSpec.Name"}, func(s *port.ScheduleSpec) { s.Name = "weekly" }},
	{"trigger", []string{"ScheduleSpec.Trigger"}, func(s *port.ScheduleSpec) { s.Trigger = port.TriggerSpec{OneShot: time.Now().Add(time.Hour)} }},
	{"timezone", []string{"ScheduleSpec.Timezone"}, func(s *port.ScheduleSpec) { s.Timezone = "" }},
	{"misfire", []string{"ScheduleSpec.Misfire"}, func(s *port.ScheduleSpec) { s.Misfire = port.MisfireFireOnceNow }},
	{"max fires", []string{"ScheduleSpec.MaxFires"}, func(s *port.ScheduleSpec) { s.MaxFires = 0 }},
	{"singleton", []string{"ScheduleSpec.Singleton"}, func(s *port.ScheduleSpec) { s.Singleton = false }},
	{"one-shot retry", []string{"ScheduleSpec.OneShotRetry", "ScheduleSpec.OneShotMaxRetries"}, func(s *port.ScheduleSpec) { s.OneShotRetry, s.OneShotMaxRetries = true, 3 }},
	{"fire timeout", []string{"ScheduleSpec.FireTimeout"}, func(s *port.ScheduleSpec) { s.FireTimeout = time.Hour }},
	{"origin", []string{"ScheduleSpec.OriginSessionID"}, func(s *port.ScheduleSpec) { s.OriginSessionID = "" }},
	{"owner", []string{"ScheduleSpec.Owner"}, func(s *port.ScheduleSpec) {
		s.Owner = &session.Principal{Issuer: "https://login.example.com", Subject: "bob"}
	}},
	{"created time", []string{"ScheduleSpec.CreatedAt"}, func(s *port.ScheduleSpec) { s.CreatedAt = s.CreatedAt.Add(time.Hour) }},
	{"placement ownership", []string{"ScheduleSpec.PlacementOwned"}, func(s *port.ScheduleSpec) { s.PlacementOwned = false }},
	{"setup record", []string{"ScheduleSpec.Setup"}, func(s *port.ScheduleSpec) { s.Setup = port.ScheduleSetup{Revoked: true} }},
	{"empty audience", nil, func(s *port.ScheduleSpec) { s.Parts[0].Audience = []string{} }},
	{"empty inline data", nil, func(s *port.ScheduleSpec) { s.Parts[1].Data = []byte{} }},
}

// TestScheduleDigestV1Golden pins version 1's encoding and digest of a fixed
// spec: a change here stops every schedule set up under version 1, so it
// needs a new version instead.
func TestScheduleDigestV1Golden(t *testing.T) {
	const wantEncoding = `{"prompt":"summarize the open issues","parts":[` +
		`{"block_kind":"","kind":"image","mime_type":"image/png","data":"iVBORw==","url":"","text":"","name":"","title":"","description":"","size":0,"audience":[],"priority":0,"last_modified":""},` +
		`{"block_kind":"","kind":"audio","mime_type":"audio/wav","data":"","url":"https://example.com/a.wav","text":"","name":"","title":"","description":"","size":0,"audience":[],"priority":0,"last_modified":""}],` +
		`"mode":"plan","mutating":false,"carry_context":true,"provider_id":"anthropic","model_id":"claude",` +
		`"max_turns":7,"max_tool_calls":30,"max_consecutive_failures":3,"profile":"",` +
		`"environment_kind":"mem","environment_id":"env-1","environment_revision":"r1","placement_scope":"scope-1"}`
	got, err := scheduleDigestEncodingV1(digestTestSpec())
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != wantEncoding {
		t.Fatalf("version 1 encoding:\n got %s\nwant %s", got, wantEncoding)
	}
	d, err := scheduleDigest(digestTestSpec(), "1")
	if err != nil {
		t.Fatal(err)
	}
	const wantValue = "c87c1b12c413b8699c17ab7afd066e705a10a5cd28db5763e6ab534cd1a185ec"
	if d.Version != "1" || d.Value != wantValue {
		t.Fatalf("digest = %+v, want version 1 with value %s", d, wantValue)
	}
}

// TestScheduleDigestCoversWhatARunDoes: changing a covered stored field
// changes the digest, and changing any other field, or a nil list to an
// empty one, does not.
func TestScheduleDigestCoversWhatARunDoes(t *testing.T) {
	base, err := scheduleDigest(digestTestSpec(), ScheduleDigestVersion)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range digestCoveredCases {
		if c.change == nil {
			continue
		}
		t.Run("covers "+c.name, func(t *testing.T) {
			spec := digestTestSpec()
			c.change(&spec)
			if got, _ := scheduleDigest(spec, ScheduleDigestVersion); got == base {
				t.Fatalf("changing %s kept the digest", c.name)
			}
		})
	}
	for _, c := range digestExcludedCases {
		t.Run("leaves out "+c.name, func(t *testing.T) {
			spec := digestTestSpec()
			c.change(&spec)
			if got, _ := scheduleDigest(spec, ScheduleDigestVersion); got != base {
				t.Fatalf("changing %s changed the digest", c.name)
			}
		})
	}
	// Empty parts and no parts are the same stored value.
	noParts, withEmpty := digestTestSpec(), digestTestSpec()
	noParts.Parts, withEmpty.Parts = nil, []session.Content{}
	a, _ := scheduleDigest(noParts, ScheduleDigestVersion)
	b, _ := scheduleDigest(withEmpty, ScheduleDigestVersion)
	if a != b {
		t.Fatal("nil and empty parts digest differently")
	}
}

// TestScheduleDigestClassifiesEveryField fails when port.ScheduleSpec, or a
// type the digest reads inside a covered field, has a field that is neither
// covered nor excluded, or a listed field that no longer exists. A field that
// decides what a run does but is missing from the digest would let a schedule
// run new behaviour on its owner's old consent.
func TestScheduleDigestClassifiesEveryField(t *testing.T) {
	covered, excluded := map[string]bool{}, map[string]bool{}
	for _, c := range digestCoveredCases {
		for _, f := range c.fields {
			covered[f] = true
		}
	}
	for _, c := range digestExcludedCases {
		for _, f := range c.fields {
			excluded[f] = true
		}
	}
	exists := map[string]bool{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for i := 0; i < typ.NumField(); i++ {
			f := typ.Field(i)
			name := typ.Name() + "." + f.Name
			exists[name] = true
			switch {
			case covered[name] && excluded[name]:
				t.Errorf("%s is listed as both covered and excluded", name)
			case covered[name]:
				elem := f.Type
				if elem.Kind() == reflect.Slice {
					elem = elem.Elem()
				}
				if elem.Kind() == reflect.Struct {
					walk(elem)
				}
			case excluded[name]:
			default:
				t.Errorf("%s is in the schedule digest's input but is neither covered nor excluded: "+
					"decide whether it changes what a run does; if it does, add it to the digest under a "+
					"NEW ScheduleDigestVersion and record it as covered; if it does not, record it as excluded", name)
			}
		}
	}
	walk(reflect.TypeOf(port.ScheduleSpec{}))

	var stale []string
	for _, set := range []map[string]bool{covered, excluded} {
		for name := range set {
			if !exists[name] {
				stale = append(stale, name)
			}
		}
	}
	sort.Strings(stale)
	for _, name := range stale {
		t.Errorf("%s is listed as covered or excluded but is no longer a field the digest reads: remove the entry", name)
	}
}

// TestScheduleDigestRefusesAnUnknownVersion: a schedule set up under a
// version this build does not know cannot be compared.
func TestScheduleDigestRefusesAnUnknownVersion(t *testing.T) {
	if _, err := scheduleDigest(digestTestSpec(), "2"); err == nil {
		t.Fatal("digest under an unknown version succeeded")
	}
}

// TestScheduleGrantIDNamesOneIncarnation: a schedule keeps its ID across
// edits, and one created again under the same key gets another.
func TestScheduleGrantIDNamesOneIncarnation(t *testing.T) {
	created := time.Date(2026, 11, 30, 9, 0, 0, 0, time.UTC)
	key := "schedule/abc\x00nightly"
	id := scheduleGrantID(key, created)
	if id != scheduleGrantID(key, created.In(time.FixedZone("x", 3600))) {
		t.Fatal("the same instant in another zone named another schedule")
	}
	if id == scheduleGrantID(key, created.Add(time.Nanosecond)) || id == scheduleGrantID("schedule/abc\x00weekly", created) {
		t.Fatal("another schedule got the same ID")
	}
	if len(id) != len("sch_")+32 {
		t.Fatalf("ID %q is not sch_ and 32 hex characters", id)
	}
}
