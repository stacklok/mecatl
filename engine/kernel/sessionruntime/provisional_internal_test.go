package sessionruntime

import (
	"slices"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// roomyLimits leave every cumulative bound far from the deltas below; tests
// tighten one field at a time.
func roomyLimits() codec.Limits {
	return codec.Limits{MaxBytes: 1000, MaxStringBytes: 100, MaxByteStringBytes: 100, MaxArrayElements: 10, MaxCollectionElements: 100}
}

func content(item, part int, kind session.ResponseContentKind, text string) modelexec.Progress {
	return modelexec.Progress{ContentDelta: &modelexec.ContentDelta{ItemIndex: item, PartIndex: part, Kind: kind, Text: text}}
}

func output(item, part int, text string) modelexec.Progress {
	return content(item, part, session.ResponseContentOutput, text)
}

func call(item int, id, name, args string) modelexec.Progress {
	d := &modelexec.RequestedCallDelta{ItemIndex: item, ProviderCallID: id, Name: name}
	if args != "" {
		d.Arguments = []byte(args)
	}
	return modelexec.Progress{CallDelta: d}
}

func usage(input int64) *session.UsageReport {
	return &session.UsageReport{
		State:   session.UsageReportActive,
		Buckets: []session.UsageBucket{{SelectedRoute: new("r"), SelectedModel: new("m"), Counters: session.UsageCounters{Input: new(input)}}},
	}
}

func build(limits codec.Limits, updates ...modelexec.Progress) *provisionalBuilder {
	b := &provisionalBuilder{limits: limits}
	for _, p := range updates {
		b.apply(p)
	}
	return b
}

func TestProvisionalCoalescesContentOutOfOrder(t *testing.T) {
	b := build(roomyLimits(),
		output(4, 1, "c"),
		content(0, 0, session.ResponseContentReasoning, "a"),
		output(4, 0, "b"),
		content(2, 0, session.ResponseContentRefusal, "r"),
		content(0, 0, session.ResponseContentReasoning, "A"),
		output(4, 1, "C"),
		output(4, 0, ""), // empty text is a no-op append to an existing part
	)
	got := b.snapshot()
	if got.Truncated {
		t.Fatal("unexpected truncation")
	}
	type item struct {
		index int
		kind  session.ResponseContentKind
		parts []ProvisionalTextPart
	}
	want := []item{
		{0, session.ResponseContentReasoning, []ProvisionalTextPart{{0, "aA"}}},
		{2, session.ResponseContentRefusal, []ProvisionalTextPart{{0, "r"}}},
		{4, session.ResponseContentOutput, []ProvisionalTextPart{{0, "b"}, {1, "cC"}}},
	}
	if len(got.Items) != len(want) {
		t.Fatalf("items = %+v", got.Items)
	}
	for i, w := range want {
		it := got.Items[i]
		if it.ItemIndex != w.index || it.Call != nil || it.Content == nil || it.Content.Kind != w.kind || !slices.Equal(it.Content.Parts, w.parts) {
			t.Fatalf("item %d = %+v %+v, want %+v", i, it, it.Content, w)
		}
	}
}

func TestProvisionalCoalescesCalls(t *testing.T) {
	b := build(roomyLimits(),
		call(3, "p1", "", `{"a"`),
		output(0, 0, "text"),
		call(3, "", "read", `:1`),
		call(1, "q", "list", ""),
		call(3, "", "", `}`),
		call(3, "p2", "", ""),
	)
	got := b.snapshot()
	if got.Truncated || len(got.Items) != 3 || got.Items[0].ItemIndex != 0 || got.Items[1].ItemIndex != 1 || got.Items[2].ItemIndex != 3 {
		t.Fatalf("snapshot = %+v", got)
	}
	for i, want := range map[int]ProvisionalCall{
		1: {ProviderCallID: "q", Name: "list"},
		2: {ProviderCallID: "p2", Name: "read", Arguments: []byte(`{"a":1}`)},
	} {
		c := got.Items[i].Call
		if c == nil || got.Items[i].Content != nil || c.ProviderCallID != want.ProviderCallID || c.Name != want.Name || string(c.Arguments) != string(want.Arguments) {
			t.Fatalf("call item %d = %+v, want %+v", i, c, want)
		}
	}
	// Accounting covers every retained byte: text, IDs, names, and arguments.
	if want := len("text") + len("q") + len("list") + len("p2") + len("read") + len(`{"a":1}`); b.bytes != want || b.elements != 4 {
		t.Fatalf("bytes = %d, elements = %d; want %d, 4", b.bytes, b.elements, want)
	}
}

func TestProvisionalUsageReplacesAndDetaches(t *testing.T) {
	first, second := usage(10), usage(20)
	b := build(roomyLimits(),
		modelexec.Progress{UsageSnapshot: first},
		output(0, 0, "x"),
		modelexec.Progress{UsageSnapshot: second},
	)
	// Mutating the caller's reports afterward never reaches the cache.
	*second.Buckets[0].Counters.Input = 99
	*second.Buckets[0].SelectedModel = "mutated"
	second.Buckets[0].SelectedRoute = nil
	got := b.snapshot()
	if got.Usage == nil || *got.Usage.Buckets[0].Counters.Input != 20 || *got.Usage.Buckets[0].SelectedModel != "m" || got.Usage.Buckets[0].SelectedRoute == nil {
		t.Fatalf("usage = %+v, want latest snapshot (20), not summed", got.Usage)
	}
	// Snapshots are detached from the cache too.
	*got.Usage.Buckets[0].Counters.Input = 7
	got.Items[0].Content.Parts[0].Text = "mutated"
	if again := b.snapshot(); *again.Usage.Buckets[0].Counters.Input != 20 || again.Items[0].Content.Parts[0].Text != "x" {
		t.Fatal("snapshot aliases the cache")
	}
}

func TestProvisionalCallReplacementAccounting(t *testing.T) {
	l := roomyLimits()
	l.MaxBytes = 10
	b := build(l, call(0, "abcd", "ef", "1234")) // 10 bytes
	requireCall := func(id, name, args string, bytes int, truncated bool) {
		t.Helper()
		got := b.snapshot()
		c := got.Items[0].Call
		if c.ProviderCallID != id || c.Name != name || string(c.Arguments) != args || b.bytes != bytes || got.Truncated != truncated {
			t.Fatalf("call = %+v (bytes %d, truncated %v); want %q %q %q (%d, %v)", c, b.bytes, got.Truncated, id, name, args, bytes, truncated)
		}
	}
	requireCall("abcd", "ef", "1234", 10, false)
	// Replacing the identifier frees its previous bytes: 10-4+1+2 = 9.
	b.apply(call(0, "z", "", "55"))
	requireCall("z", "ef", "123455", 9, false)
	// Replacing the name likewise: 9-2+2+1 = 10.
	b.apply(call(0, "", "gh", "x"))
	requireCall("z", "gh", "123455x", 10, false)
	// 10-1+1+2 = 12 overflows; the update is refused atomically, so the
	// identifier is not replaced even though it alone would fit.
	b.apply(call(0, "Q", "", "yy"))
	requireCall("z", "gh", "123455x", 10, true)
}

func TestProvisionalLimitsTruncate(t *testing.T) {
	with := func(f func(*codec.Limits)) codec.Limits {
		l := roomyLimits()
		f(&l)
		return l
	}
	cases := map[string]struct {
		limits  codec.Limits
		fit     []modelexec.Progress
		overrun modelexec.Progress
	}{
		"MaxBytes content": {
			with(func(l *codec.Limits) { l.MaxBytes = 10 }),
			[]modelexec.Progress{output(0, 0, "12345"), output(1, 0, "67890")}, output(1, 0, "x"),
		},
		"MaxBytes new call": {
			with(func(l *codec.Limits) { l.MaxBytes = 10 }),
			[]modelexec.Progress{output(0, 0, "12345678")}, call(1, "id", "n", ""),
		},
		"MaxBytes call arguments": {
			with(func(l *codec.Limits) { l.MaxBytes = 10 }),
			[]modelexec.Progress{output(0, 0, "12345"), call(1, "", "", "1234")}, call(1, "", "", "56"),
		},
		"MaxStringBytes concatenated text": {
			with(func(l *codec.Limits) { l.MaxStringBytes = 5 }),
			[]modelexec.Progress{output(0, 0, "abc"), output(0, 0, "de"), output(0, 1, "fghij")}, output(0, 0, "f"),
		},
		"MaxStringBytes call name": {
			with(func(l *codec.Limits) { l.MaxStringBytes = 3 }),
			[]modelexec.Progress{call(0, "abc", "def", "")}, call(0, "", "ghij", ""),
		},
		"MaxByteStringBytes concatenated arguments": {
			with(func(l *codec.Limits) { l.MaxByteStringBytes = 4 }),
			[]modelexec.Progress{call(0, "", "", "12"), call(0, "", "", "34")}, call(0, "", "", "5"),
		},
		"MaxArrayElements content items": {
			with(func(l *codec.Limits) { l.MaxArrayElements = 2 }),
			[]modelexec.Progress{output(0, 0, "a"), call(5, "", "", "")}, output(3, 0, "b"),
		},
		"MaxArrayElements call items": {
			with(func(l *codec.Limits) { l.MaxArrayElements = 2 }),
			[]modelexec.Progress{output(0, 0, "a"), call(5, "", "", "")}, call(1, "", "", ""),
		},
		"MaxArrayElements parts": {
			with(func(l *codec.Limits) { l.MaxArrayElements = 2 }),
			[]modelexec.Progress{output(0, 0, "a"), output(0, 7, "b")}, output(0, 3, "c"),
		},
		"MaxCollectionElements items and parts": {
			with(func(l *codec.Limits) { l.MaxCollectionElements = 3 }),
			[]modelexec.Progress{output(0, 0, "a"), output(0, 1, "b")}, output(1, 0, "c"),
		},
		"MaxCollectionElements call item": {
			with(func(l *codec.Limits) { l.MaxCollectionElements = 2 }),
			[]modelexec.Progress{output(0, 0, "a")}, call(1, "", "", ""),
		},
		"content on call item": {
			roomyLimits(),
			[]modelexec.Progress{call(0, "id", "n", "{}")}, output(0, 0, "x"),
		},
		"call on content item": {
			roomyLimits(),
			[]modelexec.Progress{output(0, 0, "x")}, call(0, "id", "", ""),
		},
		"kind conflict": {
			roomyLimits(),
			[]modelexec.Progress{output(0, 0, "x")}, content(0, 1, session.ResponseContentReasoning, "y"),
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			b := build(tc.limits, tc.fit...)
			before := b.snapshot()
			if before.Truncated {
				t.Fatalf("fitting updates truncated: %+v", before)
			}
			if got := b.apply(tc.overrun); got != progressTruncated {
				t.Fatalf("overrun apply() = %v, want progressTruncated", got)
			}
			after := b.snapshot()
			if !after.Truncated {
				t.Fatal("overrun did not truncate")
			}
			after.Truncated = false
			requireSameProvisional(t, after, before)
			// Truncation stops growth and suppresses further content/call
			// forwarding, even for updates that would fit, while usage
			// replacement and forwarding continue.
			if got := b.apply(output(0, 0, "z")); got != progressDrop {
				t.Fatalf("post-truncation content apply() = %v, want progressDrop", got)
			}
			if got := b.apply(call(9, "", "", "z")); got != progressDrop {
				t.Fatalf("post-truncation call apply() = %v, want progressDrop", got)
			}
			if got := b.apply(modelexec.Progress{UsageSnapshot: usage(5)}); got != progressForward {
				t.Fatalf("post-truncation usage apply() = %v, want progressForward", got)
			}
			final := b.snapshot()
			if !final.Truncated || final.Usage == nil || *final.Usage.Buckets[0].Counters.Input != 5 {
				t.Fatalf("after truncation = %+v", final)
			}
			final.Truncated, final.Usage = false, nil
			requireSameProvisional(t, final, before)
		})
	}
}

// requireSameProvisional compares two snapshots field by field.
func requireSameProvisional(t *testing.T, got, want *ProvisionalInvocation) {
	t.Helper()
	if (got == nil) != (want == nil) {
		t.Fatalf("provisional = %+v, want %+v", got, want)
	}
	if got == nil {
		return
	}
	if got.Truncated != want.Truncated ||
		(got.Usage == nil) != (want.Usage == nil) || (got.Usage != nil && !got.Usage.Equal(*want.Usage)) ||
		(got.Status == nil) != (want.Status == nil) || (got.Status != nil && !got.Status.Equal(*want.Status)) ||
		len(got.Items) != len(want.Items) {
		t.Fatalf("provisional = %+v, want %+v", got, want)
	}
	for i := range got.Items {
		g, w := got.Items[i], want.Items[i]
		if g.ItemIndex != w.ItemIndex || (g.Content == nil) != (w.Content == nil) || (g.Call == nil) != (w.Call == nil) {
			t.Fatalf("item %d = %+v, want %+v", i, g, w)
		}
		if g.Content != nil && (g.Content.Kind != w.Content.Kind || !slices.Equal(g.Content.Parts, w.Content.Parts)) {
			t.Fatalf("item %d content = %+v, want %+v", i, g.Content, w.Content)
		}
		if g.Call != nil && (g.Call.ProviderCallID != w.Call.ProviderCallID || g.Call.Name != w.Call.Name || string(g.Call.Arguments) != string(w.Call.Arguments)) {
			t.Fatalf("item %d call = %+v, want %+v", i, g.Call, w.Call)
		}
	}
}

func statusUpdate(phase modelexec.InvocationStatusPhase, attempt int, summary string) modelexec.Progress {
	return modelexec.Progress{Status: &modelexec.InvocationStatus{
		Phase:   phase,
		Attempt: attempt,
		Summary: summary,
	}}
}

func clearedStatus() modelexec.Progress {
	return modelexec.Progress{Status: &modelexec.InvocationStatus{Phase: modelexec.InvocationStatusCleared}}
}

func TestProvisionalStatusLifecycleAndEmptySnapshot(t *testing.T) {
	b := &provisionalBuilder{limits: roomyLimits()}
	if !b.empty() || b.snapshot() != nil {
		t.Fatalf("fresh builder: empty=%v snapshot=%+v; want empty/nil", b.empty(), b.snapshot())
	}
	// Redundant clear on empty builder drops without populating state.
	if got := b.apply(clearedStatus()); got != progressDrop {
		t.Fatalf("redundant clear apply() = %v, want progressDrop", got)
	}
	if !b.empty() || b.snapshot() != nil {
		t.Fatalf("after redundant clear: empty=%v snapshot=%+v", b.empty(), b.snapshot())
	}

	// Trouble status populates snapshot outside element/byte budgets.
	waiting := statusUpdate(modelexec.InvocationStatusWaitingRetry, 1, "rate limit")
	if got := b.apply(waiting); got != progressForward {
		t.Fatalf("waiting apply() = %v, want progressForward", got)
	}
	if b.empty() || b.elements != 0 || b.bytes != 0 {
		t.Fatalf("after waiting: empty=%v elements=%d bytes=%d", b.empty(), b.elements, b.bytes)
	}
	snap := b.snapshot()
	if snap == nil || snap.Status == nil || !snap.Status.Equal(*waiting.Status) || snap.Items != nil || snap.Usage != nil || snap.Truncated {
		t.Fatalf("snapshot = %+v", snap)
	}
	// Mutating returned snapshot never aliases builder status.
	snap.Status.Summary = "mutated"
	if again := b.snapshot(); again.Status.Summary != "rate limit" {
		t.Fatalf("snapshot aliased builder status: %+v", again.Status)
	}

	// Explicit clear drops back to empty/nil when no items/usage/truncation exist.
	if got := b.apply(clearedStatus()); got != progressForward {
		t.Fatalf("clear apply() = %v, want progressForward", got)
	}
	if !b.empty() || b.snapshot() != nil {
		t.Fatalf("after clear: empty=%v snapshot=%+v; want empty/nil", b.empty(), b.snapshot())
	}
	if got := b.apply(clearedStatus()); got != progressDrop {
		t.Fatalf("second clear apply() = %v, want progressDrop", got)
	}

	// Usage does not clear active status; ContentDelta and CallDelta do.
	b.apply(waiting)
	if got := b.apply(modelexec.Progress{UsageSnapshot: usage(11)}); got != progressForward {
		t.Fatalf("usage apply() = %v, want progressForward", got)
	}
	if snap := b.snapshot(); snap == nil || snap.Status == nil || snap.Usage == nil {
		t.Fatalf("usage cleared status: %+v", snap)
	}
	if got := b.apply(output(0, 0, "hi")); got != progressForward {
		t.Fatalf("content apply() = %v, want progressForward", got)
	}
	if snap := b.snapshot(); snap == nil || snap.Status != nil {
		t.Fatalf("content did not clear status: %+v", snap)
	}
	b.apply(statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall"))
	if got := b.apply(call(1, "c1", "read", "{}")); got != progressForward {
		t.Fatalf("call apply() = %v, want progressForward", got)
	}
	if snap := b.snapshot(); snap == nil || snap.Status != nil {
		t.Fatalf("call did not clear status: %+v", snap)
	}
}

func TestProvisionalStatusAcrossTruncationTransitions(t *testing.T) {
	l := roomyLimits()
	l.MaxBytes = 4
	b := build(l, output(0, 0, "abcd"))
	b.apply(statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stall"))

	// Delta overflowing budget while status is active clears status and truncates.
	if got := b.apply(output(0, 0, "e")); got != progressClearAndTruncated {
		t.Fatalf("overflow apply() = %v, want progressClearAndTruncated", got)
	}
	if snap := b.snapshot(); snap == nil || !snap.Truncated || snap.Status != nil {
		t.Fatalf("after clear+truncate: %+v", snap)
	}

	// Status updates still apply after truncation; suppressed deltas clear them once.
	stall := statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "stalled again")
	if got := b.apply(stall); got != progressForward {
		t.Fatalf("post-truncation status apply() = %v, want progressForward", got)
	}
	if snap := b.snapshot(); snap == nil || !snap.Truncated || snap.Status == nil || !snap.Status.Equal(*stall.Status) {
		t.Fatalf("after post-truncation status: %+v", snap)
	}
	if got := b.apply(output(0, 0, "more")); got != progressClearStatus {
		t.Fatalf("post-truncation content apply() with status = %v, want progressClearStatus", got)
	}
	if snap := b.snapshot(); snap == nil || !snap.Truncated || snap.Status != nil {
		t.Fatalf("after post-truncation clear: %+v", snap)
	}
	if got := b.apply(call(2, "c2", "fn", "{}")); got != progressDrop {
		t.Fatalf("post-truncation call apply() without status = %v, want progressDrop", got)
	}
	// Post-truncation explicit clear also forwards when status is active.
	b.apply(stall)
	if got := b.apply(clearedStatus()); got != progressForward {
		t.Fatalf("post-truncation explicit clear = %v, want progressForward", got)
	}
	if got := b.apply(clearedStatus()); got != progressDrop {
		t.Fatalf("post-truncation redundant clear = %v, want progressDrop", got)
	}

	// CallDelta triggering truncation while status is active clears status and truncates,
	// and a suppressed post-truncation CallDelta clears an active status once.
	bc := build(l, call(0, "ab", "cd", ""))
	bc.apply(statusUpdate(modelexec.InvocationStatusWaitingUpstream, 0, "call stall"))
	if got := bc.apply(call(0, "", "", "e")); got != progressClearAndTruncated {
		t.Fatalf("call overflow apply() = %v, want progressClearAndTruncated", got)
	}
	if snap := bc.snapshot(); snap == nil || !snap.Truncated || snap.Status != nil {
		t.Fatalf("after call clear+truncate: %+v", snap)
	}
	bc.apply(stall)
	if got := bc.apply(call(0, "", "", "more")); got != progressClearStatus {
		t.Fatalf("post-truncation call apply() with status = %v, want progressClearStatus", got)
	}
	if got := bc.apply(call(0, "", "", "again")); got != progressDrop {
		t.Fatalf("post-truncation call apply() without status = %v, want progressDrop", got)
	}
}
