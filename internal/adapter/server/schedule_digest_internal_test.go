package server

import (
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
	covered := map[string]func(*port.ScheduleSpec){
		"prompt":            func(s *port.ScheduleSpec) { s.Prompt += "!" },
		"part data":         func(s *port.ScheduleSpec) { s.Parts[0].Data = []byte("other") },
		"part URL":          func(s *port.ScheduleSpec) { s.Parts[1].URL = "https://example.com/b.wav" },
		"part MIME type":    func(s *port.ScheduleSpec) { s.Parts[0].MIMEType = "image/jpeg" },
		"parts dropped":     func(s *port.ScheduleSpec) { s.Parts = nil },
		"mode":              func(s *port.ScheduleSpec) { s.Mode = session.ModeDefault },
		"mode left unset":   func(s *port.ScheduleSpec) { s.Mode = "" },
		"mutating":          func(s *port.ScheduleSpec) { s.Mutating = true },
		"carry context":     func(s *port.ScheduleSpec) { s.CarryContext = false },
		"provider":          func(s *port.ScheduleSpec) { s.Selector.ProviderID = "openai" },
		"model":             func(s *port.ScheduleSpec) { s.Selector.ModelID = "" },
		"max turns":         func(s *port.ScheduleSpec) { s.Limits.MaxTurns++ },
		"max tool calls":    func(s *port.ScheduleSpec) { s.Limits.MaxToolCalls = 0 },
		"max failures":      func(s *port.ScheduleSpec) { s.Limits.MaxConsecutiveFailures++ },
		"profile":           func(s *port.ScheduleSpec) { s.Profile = string(ProfileNoFS) },
		"environment kind":  func(s *port.ScheduleSpec) { s.EnvironmentRef.Kind = session.EnvKindLocal },
		"environment ID":    func(s *port.ScheduleSpec) { s.EnvironmentRef.ID = "env-2" },
		"environment rev":   func(s *port.ScheduleSpec) { s.EnvironmentRef.Revision = "r2" },
		"placement scope":   func(s *port.ScheduleSpec) { s.PlacementScope = "scope-2" },
		"part block kind":   func(s *port.ScheduleSpec) { s.Parts[0].BlockKind = session.BlockImage },
		"part text":         func(s *port.ScheduleSpec) { s.Parts[0].Text = "alt" },
		"part audience set": func(s *port.ScheduleSpec) { s.Parts[0].Audience = []string{"user"} },
	}
	for name, change := range covered {
		t.Run("covers "+name, func(t *testing.T) {
			spec := digestTestSpec()
			change(&spec)
			if got, _ := scheduleDigest(spec, ScheduleDigestVersion); got == base {
				t.Fatalf("changing %s kept the digest", name)
			}
		})
	}
	excluded := map[string]func(*port.ScheduleSpec){
		"name":           func(s *port.ScheduleSpec) { s.Name = "weekly" },
		"trigger":        func(s *port.ScheduleSpec) { s.Trigger = port.TriggerSpec{OneShot: time.Now().Add(time.Hour)} },
		"timezone":       func(s *port.ScheduleSpec) { s.Timezone = "" },
		"misfire":        func(s *port.ScheduleSpec) { s.Misfire = port.MisfireFireOnceNow },
		"max fires":      func(s *port.ScheduleSpec) { s.MaxFires = 0 },
		"singleton":      func(s *port.ScheduleSpec) { s.Singleton = false },
		"one-shot retry": func(s *port.ScheduleSpec) { s.OneShotRetry, s.OneShotMaxRetries = true, 3 },
		"fire timeout":   func(s *port.ScheduleSpec) { s.FireTimeout = time.Hour },
		"origin":         func(s *port.ScheduleSpec) { s.OriginSessionID = "" },
		"owner": func(s *port.ScheduleSpec) {
			s.Owner = &session.Principal{Issuer: "https://login.example.com", Subject: "bob"}
		},
		"created time":        func(s *port.ScheduleSpec) { s.CreatedAt = s.CreatedAt.Add(time.Hour) },
		"placement ownership": func(s *port.ScheduleSpec) { s.PlacementOwned = false },
		"setup record":        func(s *port.ScheduleSpec) { s.Setup = port.ScheduleSetup{Revoked: true} },
		"empty audience":      func(s *port.ScheduleSpec) { s.Parts[0].Audience = []string{} },
		"empty inline data":   func(s *port.ScheduleSpec) { s.Parts[1].Data = []byte{} },
	}
	for name, change := range excluded {
		t.Run("leaves out "+name, func(t *testing.T) {
			spec := digestTestSpec()
			change(&spec)
			if got, _ := scheduleDigest(spec, ScheduleDigestVersion); got != base {
				t.Fatalf("changing %s changed the digest", name)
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
