package toolcatalog_test

import (
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/session"
	"github.com/stacklok/mecatl/engine/kernel/sessionruntime"
	"github.com/stacklok/mecatl/engine/kernel/toolcatalog"
)

// syncFixture is one SessionRuntime whose accepted snapshots drive PrepareTurn
// on a Catalog bound to its session.
type syncFixture struct {
	c  *toolcatalog.Catalog
	rt *sessionruntime.SessionRuntime
}

func newSyncFixture(t *testing.T, policy toolcatalog.SyncPolicy) *syncFixture {
	t.Helper()
	rt := newRuntime(t, newGroup(t, &recordingStorage{}))
	return &syncFixture{c: newSessionCatalog(t, rt.SessionID(), toolcatalog.Config{SyncPolicy: policy}), rt: rt}
}

func (f *syncFixture) prepare(t *testing.T, turn int) func(*sessionruntime.Authoring) error {
	t.Helper()
	return prepareTurn(t, f.c, f.rt, turn)
}

func (f *syncFixture) requireCatalog(t *testing.T, want ...string) {
	t.Helper()
	if got := catalogNames(t, rtSnapshot(t, f.rt)); !slices.Equal(got, want) {
		t.Fatalf("accepted catalog = %v; want %v", got, want)
	}
}

func TestSyncPolicyValidAndString(t *testing.T) {
	t.Parallel()
	var zero toolcatalog.SyncPolicy
	if zero != toolcatalog.SyncExplicitOnly {
		t.Fatalf("zero SyncPolicy = %v; want SyncExplicitOnly", zero)
	}
	for _, tc := range []struct {
		p     toolcatalog.SyncPolicy
		valid bool
		str   string
	}{
		{toolcatalog.SyncExplicitOnly, true, "explicit-only"},
		{toolcatalog.SyncOnRunStart, true, "on-run-start"},
		{toolcatalog.SyncOnChange, true, "on-change"},
		{toolcatalog.SyncOnChange + 1, false, "SyncPolicy(3)"},
		{-1, false, "SyncPolicy(-1)"},
	} {
		if got := tc.p.Valid(); got != tc.valid {
			t.Errorf("%v.Valid() = %t; want %t", tc.p, got, tc.valid)
		}
		if got := tc.p.String(); got != tc.str {
			t.Errorf("String() = %q; want %q", got, tc.str)
		}
	}
}

func TestPrepareTurnPublishesAbsentCatalog(t *testing.T) {
	t.Parallel()
	for _, policy := range []toolcatalog.SyncPolicy{toolcatalog.SyncExplicitOnly, toolcatalog.SyncOnRunStart, toolcatalog.SyncOnChange} {
		t.Run(policy.String()+"/with tools", func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t, policy)
			mustRegister(t, f.c, &fakeAdapter{id: "z"}, entries("zeta", "beta"))
			mustRegister(t, f.c, &fakeAdapter{id: "a"}, entries("alpha"))
			// Absence publishes even mid-run.
			author := f.prepare(t, 2)
			if author == nil {
				t.Fatal("PrepareTurn() proposed nothing for an absent catalog")
			}
			apply(t, f.rt, author)
			f.requireCatalog(t, "alpha", "beta", "zeta")
			if f.prepare(t, 1) != nil || f.prepare(t, 2) != nil {
				t.Fatal("PrepareTurn() republished an accepted catalog")
			}
		})
		t.Run(policy.String()+"/without tools", func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t, policy)
			author := f.prepare(t, 1)
			if author == nil {
				t.Fatal("PrepareTurn() did not publish an explicit empty catalog")
			}
			apply(t, f.rt, author)
			cat, ok := rtSnapshot(t, f.rt).ToolCatalog()
			if !ok || cat.Tools().Len() != 0 {
				t.Fatalf("ToolCatalog() = %v present=%t; want explicit empty", cat.Tools().Len(), ok)
			}
			if f.prepare(t, 1) != nil || f.prepare(t, 2) != nil {
				t.Fatal("PrepareTurn() republished an accepted empty catalog")
			}
		})
	}
}

// TestCatalogMatchIsCanonical proves the accepted catalog matches a projection
// only with identical tool order, names, descriptions, and ArgumentSchema
// bytes.
func TestCatalogMatchIsCanonical(t *testing.T) {
	t.Parallel()
	registered := []toolcatalog.ToolEntry{entry("read"), entry("write")}
	cases := []struct {
		name     string
		accepted session.ToolCatalog
		publish  bool
	}{
		{"identical", catalogOf(registered...), false},
		{"reordered", catalogOf(entry("write"), entry("read")), true},
		{"schema bytes differ", session.ToolCatalog{Tools: []session.ToolDefinition{def("read", "tool read", `{"type": "object"}`), def("write", "tool write", objectSchema)}}, true},
		{"description differs", session.ToolCatalog{Tools: []session.ToolDefinition{def("read", "tool read", objectSchema), def("write", "other", objectSchema)}}, true},
		{"tool missing", catalogOf(entry("read")), true},
		{"extra tool", catalogOf(entry("list"), entry("read"), entry("write")), true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newSyncFixture(t, toolcatalog.SyncOnChange)
			mustRegister(t, f.c, &fakeAdapter{id: "ws"}, registered)
			commitCatalogRT(t, f.rt, tc.accepted)
			author := f.prepare(t, 2)
			if (author != nil) != tc.publish {
				t.Fatalf("PrepareTurn() published=%t; want %t", author != nil, tc.publish)
			}
			if author != nil {
				apply(t, f.rt, author)
				f.requireCatalog(t, "read", "write")
				if f.prepare(t, 2) != nil {
					t.Fatal("canonical projection republished")
				}
			}
		})
	}
}

func TestSyncExplicitOnlyLifecycle(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, toolcatalog.SyncExplicitOnly)
	mustRegister(t, f.c, &fakeAdapter{id: "ws"}, entries("read", "write"))
	apply(t, f.rt, f.prepare(t, 1))
	f.requireCatalog(t, "read", "write")

	// Unrequested live drift is not published, on a new run or mid-run.
	if err := f.c.Update("ws", entries("read", "search", "write")); err != nil {
		t.Fatal(err)
	}
	for _, turn := range []int{1, 2} {
		if f.prepare(t, turn) != nil {
			t.Fatalf("turn %d published unrequested drift", turn)
		}
	}

	// RequestSync publishes; an unaccepted proposal survives unrelated commits.
	f.c.RequestSync()
	var author func(*sessionruntime.Authoring) error
	for i := range 3 {
		if author = f.prepare(t, 2); author == nil {
			t.Fatalf("attempt %d after RequestSync proposed nothing", i)
		}
		commitUnrelated(t, f.rt, "unrelated")
	}
	apply(t, f.rt, author)
	f.requireCatalog(t, "read", "search", "write")

	// Acceptance acknowledges the request; later drift stays unpublished.
	if f.prepare(t, 2) != nil {
		t.Fatal("accepted catalog proposed again")
	}
	if err := f.c.Update("ws", entries("list", "read", "search", "write")); err != nil {
		t.Fatal(err)
	}
	if f.prepare(t, 1) != nil || f.prepare(t, 2) != nil {
		t.Fatal("drift after acknowledgement published")
	}
}

func TestRequestSyncAcknowledgedByMatchingCatalog(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, toolcatalog.SyncExplicitOnly)
	mustRegister(t, f.c, &fakeAdapter{id: "ws"}, entries("read"))
	apply(t, f.rt, f.prepare(t, 1))

	f.c.RequestSync()
	if f.prepare(t, 2) != nil {
		t.Fatal("RequestSync with a matching catalog proposed a catalog")
	}
	if err := f.c.Update("ws", entries("read", "write")); err != nil {
		t.Fatal(err)
	}
	if f.prepare(t, 2) != nil {
		t.Fatal("RequestSync survived acknowledgement by a matching catalog")
	}
}

func TestRequestSyncSurvivesOutOfBandMismatch(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, toolcatalog.SyncExplicitOnly)
	mustRegister(t, f.c, &fakeAdapter{id: "ws"}, entries("read"))
	apply(t, f.rt, f.prepare(t, 1))
	if err := f.c.Update("ws", entries("read", "write")); err != nil {
		t.Fatal(err)
	}
	f.c.RequestSync()
	if f.prepare(t, 2) == nil {
		t.Fatal("RequestSync proposed nothing")
	}
	// A different catalog accepted out of band does not acknowledge the
	// pending projection.
	commitCatalogRT(t, f.rt, catalogOf(entry("other")))
	author := f.prepare(t, 2)
	if author == nil {
		t.Fatal("RequestSync lost after an unrelated catalog was accepted")
	}
	apply(t, f.rt, author)
	f.requireCatalog(t, "read", "write")
}

func TestSyncOnRunStart(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, toolcatalog.SyncOnRunStart)
	mustRegister(t, f.c, &fakeAdapter{id: "ws"}, entries("read"))
	apply(t, f.rt, f.prepare(t, 2))
	if f.prepare(t, 1) != nil {
		t.Fatal("unchanged catalog republished on run start")
	}

	if err := f.c.Update("ws", entries("read", "write")); err != nil {
		t.Fatal(err)
	}
	if f.prepare(t, 2) != nil {
		t.Fatal("mid-run drift published without RequestSync")
	}
	if f.prepare(t, 1) == nil {
		t.Fatal("drift not published on run start")
	}
	// Not accepted: mid-run turns hold steady until RequestSync.
	if f.prepare(t, 3) != nil {
		t.Fatal("mid-run drift published without RequestSync")
	}
	f.c.RequestSync()
	author := f.prepare(t, 3)
	if author == nil {
		t.Fatal("RequestSync not published mid-run")
	}
	apply(t, f.rt, author)
	f.requireCatalog(t, "read", "write")
	if f.prepare(t, 1) != nil {
		t.Fatal("accepted catalog republished")
	}
}

func TestSyncOnChange(t *testing.T) {
	t.Parallel()
	f := newSyncFixture(t, toolcatalog.SyncOnChange)
	mustRegister(t, f.c, &fakeAdapter{id: "ws"}, entries("read"))
	apply(t, f.rt, f.prepare(t, 1))
	for i, names := range [][]string{{"read", "write"}, {"write"}} {
		if err := f.c.Update("ws", entries(names...)); err != nil {
			t.Fatal(err)
		}
		author := f.prepare(t, 2+i)
		if author == nil {
			t.Fatalf("drift %v not published", names)
		}
		apply(t, f.rt, author)
		f.requireCatalog(t, names...)
		if f.prepare(t, 2+i) != nil {
			t.Fatal("matching catalog published")
		}
	}
}
