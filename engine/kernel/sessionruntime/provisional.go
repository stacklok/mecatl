package sessionruntime

import (
	"bytes"
	"cmp"
	"slices"
	"strings"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	"github.com/stacklok/mecatl/engine/kernel/modelexec"
	"github.com/stacklok/mecatl/engine/kernel/session"
)

// ProvisionalInvocation is a detached, display-only snapshot of the streamed
// progress and active trouble status of the single active, not yet resolved
// model request. It is held only in memory, never persisted, and never replaces
// durable history: once the outcome commit resolves, the canonical
// ModelResponse or InvocationFailure in the committed Snapshot supersedes it.
//
// Provisional: the coalescing model (content keyed by item and part index,
// calls keyed by item index) and transient status surface follow
// modelexec.Progress and need provider and resilience-wrapper usage experience;
// revisit with real streaming and retry adapters.
type ProvisionalInvocation struct {
	// Run is the run handle that streamed this invocation.
	Run *Run
	// RunID is the accepted run of the request.
	RunID session.RunID
	// RequestID is the accepted ModelRequest being answered.
	RequestID session.ModelRequestID
	// Items are coalesced items in ascending ItemIndex order; nil when none.
	Items []ProvisionalItem
	// Usage is the latest complete provisional usage snapshot for this single
	// request (not the whole session), or nil.
	Usage *session.UsageReport
	// Status is the latest active transient trouble status (retry backoff,
	// retry attempt, circuit-breaker wait, or slow-upstream stall) for this
	// invocation, or nil when no trouble status is active. When non-nil,
	// Status.Phase is never modelexec.InvocationStatusCleared.
	Status *modelexec.InvocationStatus
	// Truncated reports that cumulative Config.Session.Policy.PayloadLimits
	// overflowed or that a delta conflicted with an item's branch or content
	// kind. Items then freeze and further content/call EventModelProgress
	// updates are suppressed; reconcile to the committed ModelResponse. Usage
	// and Status replacement and forwarding continue, and a suppressed
	// post-truncation content/call delta clears any active Status by publishing
	// an explicit modelexec.InvocationStatusCleared update.
	Truncated bool
}

// Clone returns a deep copy sharing no mutable backing with p.
func (p ProvisionalInvocation) Clone() ProvisionalInvocation {
	if p.Items != nil {
		items := make([]ProvisionalItem, len(p.Items))
		for i, it := range p.Items {
			items[i] = it.clone()
		}
		p.Items = items
	}
	if p.Usage != nil {
		u := p.Usage.Clone()
		p.Usage = &u
	}
	if p.Status != nil {
		s := p.Status.Clone()
		p.Status = &s
	}
	return p
}

// ProvisionalItem is one coalesced response item: exactly one of Content or
// Call is set.
type ProvisionalItem struct {
	// ItemIndex is the provisional display coordinate from modelexec.Progress;
	// it need not match the committed ModelResponse.Items index.
	ItemIndex int
	// Content is coalesced content text, or nil for a call.
	Content *ProvisionalContent
	// Call is a coalesced display-only call, or nil for content.
	Call *ProvisionalCall
}

// clone deep-copies the item's branch.
func (it ProvisionalItem) clone() ProvisionalItem {
	if it.Content != nil {
		c := ProvisionalContent{Kind: it.Content.Kind, Parts: slices.Clone(it.Content.Parts)}
		it.Content = &c
	}
	if it.Call != nil {
		c := *it.Call
		c.Arguments = bytes.Clone(c.Arguments)
		it.Call = &c
	}
	return it
}

// ProvisionalContent is coalesced text of one content item.
type ProvisionalContent struct {
	// Kind is the item's content kind, fixed by its first delta.
	Kind session.ResponseContentKind
	// Parts are text parts in ascending PartIndex order.
	Parts []ProvisionalTextPart
}

// ProvisionalTextPart is the concatenated text of one content part.
type ProvisionalTextPart struct {
	// PartIndex is the provisional display coordinate within the item.
	PartIndex int
	// Text is the concatenation of the part's deltas in arrival order.
	Text string
}

// ProvisionalCall is a coalesced, strictly display-only requested call. It
// grants no tool-execution authority and names no session.RequestedCallID.
type ProvisionalCall struct {
	// ProviderCallID is the latest non-empty provider call identifier.
	ProviderCallID string
	// Name is the latest non-empty tool name.
	Name string
	// Arguments are the concatenated argument bytes in arrival order.
	Arguments []byte
}

// provisionalBuilder coalesces the active request's Progress into a bounded
// in-memory tip cache. It is guarded by SessionRuntime.mu and owned by the
// runtime from the request's first Progress until its outcome resolves.
//
// Every limit is checked before the state it governs grows, so a refused delta
// leaves the items unchanged and only sets truncated. Appends are amortized
// O(1) in delta size; index lookups are O(log n) binary searches.
type provisionalBuilder struct {
	run       *Run
	requestID session.ModelRequestID
	limits    codec.Limits

	// items are kept sorted by index; pointers keep strings.Builder backing
	// stable across inserts.
	items []*provisionalItem
	// elements counts items plus parts against MaxCollectionElements; bytes
	// counts text, call identifier, name, and argument bytes against MaxBytes.
	elements, bytes int
	usage           *session.UsageReport
	status          *modelexec.InvocationStatus
	truncated       bool
}

// provisionalItem is a builder item with exactly one branch set.
type provisionalItem struct {
	index   int
	content *provisionalContent
	call    *provisionalCall
}

type provisionalContent struct {
	kind  session.ResponseContentKind
	parts []*provisionalPart
}

type provisionalPart struct {
	index int
	text  strings.Builder
}

type provisionalCall struct {
	providerCallID, name string
	args                 []byte
}

func compareItem(it *provisionalItem, index int) int { return cmp.Compare(it.index, index) }

func comparePart(p *provisionalPart, index int) int { return cmp.Compare(p.index, index) }

// progressAction describes how SessionRuntime should publish a Progress update
// after folding it into the provisional tip cache.
type progressAction int

const (
	// progressForward publishes the update as EventModelProgress.
	progressForward progressAction = iota
	// progressTruncated reports the false->true truncation transition when no
	// trouble status was active; the runtime publishes one
	// EventProvisionalTruncated and drops the update.
	progressTruncated
	// progressClearAndTruncated reports a delta that both cleared an active
	// trouble status and triggered the false->true truncation transition; the
	// runtime publishes EventModelProgress(InvocationStatusCleared) followed by
	// EventProvisionalTruncated.
	progressClearAndTruncated
	// progressClearStatus reports a suppressed post-truncation content/call
	// delta that cleared an active trouble status; the runtime publishes one
	// EventModelProgress(InvocationStatusCleared).
	progressClearStatus
	// progressDrop suppresses an update without publishing any event (redundant
	// InvocationStatusCleared or post-truncation delta with no active status).
	progressDrop
)

// apply folds one validated Progress update into the cache and returns the
// publication action for subscribers.
func (b *provisionalBuilder) apply(p modelexec.Progress) progressAction {
	switch {
	case p.Status != nil:
		if p.Status.Phase == modelexec.InvocationStatusCleared {
			if b.status == nil {
				return progressDrop
			}
			b.status = nil
			return progressForward
		}
		s := p.Status.Clone()
		b.status = &s
		return progressForward
	case p.UsageSnapshot != nil:
		u := p.UsageSnapshot.Clone()
		b.usage = &u
		return progressForward
	case p.ContentDelta != nil || p.CallDelta != nil:
		if b.truncated {
			if b.status != nil {
				b.status = nil
				return progressClearStatus
			}
			return progressDrop
		}
		hadStatus := b.status != nil
		b.status = nil
		if p.ContentDelta != nil {
			b.applyContent(*p.ContentDelta)
		} else {
			b.applyCall(*p.CallDelta)
		}
		if b.truncated {
			if hadStatus {
				return progressClearAndTruncated
			}
			return progressTruncated
		}
		return progressForward
	default:
		return progressDrop
	}
}

// applyContent appends d's text to its part, creating the item and part as
// needed, or truncates on a branch/kind conflict or limit overflow.
func (b *provisionalBuilder) applyContent(d modelexec.ContentDelta) {
	l := b.limits
	i, found := slices.BinarySearchFunc(b.items, d.ItemIndex, compareItem)
	newElems := 0
	var it *provisionalItem
	if found {
		it = b.items[i]
		if it.content == nil || it.content.kind != d.Kind {
			b.truncated = true
			return
		}
	} else {
		if len(b.items) >= l.MaxArrayElements {
			b.truncated = true
			return
		}
		newElems++
	}
	var parts []*provisionalPart
	if it != nil {
		parts = it.content.parts
	}
	j, partFound := slices.BinarySearchFunc(parts, d.PartIndex, comparePart)
	current := 0
	if partFound {
		current = parts[j].text.Len()
	} else {
		if len(parts) >= l.MaxArrayElements {
			b.truncated = true
			return
		}
		newElems++
	}
	if newElems > l.MaxCollectionElements-b.elements ||
		len(d.Text) > l.MaxStringBytes-current || len(d.Text) > l.MaxBytes-b.bytes {
		b.truncated = true
		return
	}
	if it == nil {
		it = &provisionalItem{index: d.ItemIndex, content: &provisionalContent{kind: d.Kind}}
		b.items = slices.Insert(b.items, i, it)
	}
	var part *provisionalPart
	if partFound {
		part = it.content.parts[j]
	} else {
		part = &provisionalPart{index: d.PartIndex}
		it.content.parts = slices.Insert(it.content.parts, j, part)
	}
	part.text.WriteString(d.Text)
	b.elements += newElems
	b.bytes += len(d.Text)
}

// applyCall updates d's call, creating the item as needed, or truncates on a
// branch conflict or limit overflow. All checks precede any mutation.
func (b *provisionalBuilder) applyCall(d modelexec.RequestedCallDelta) {
	l := b.limits
	i, found := slices.BinarySearchFunc(b.items, d.ItemIndex, compareItem)
	newElems := 0
	var c *provisionalCall
	if found {
		c = b.items[i].call
		if c == nil {
			b.truncated = true
			return
		}
	} else {
		if len(b.items) >= l.MaxArrayElements || l.MaxCollectionElements-b.elements < 1 {
			b.truncated = true
			return
		}
		newElems = 1
	}
	currentArgs, replaced := 0, 0
	if c != nil {
		currentArgs = len(c.args)
		if d.ProviderCallID != "" {
			replaced += len(c.providerCallID)
		}
		if d.Name != "" {
			replaced += len(c.name)
		}
	}
	if len(d.ProviderCallID) > l.MaxStringBytes || len(d.Name) > l.MaxStringBytes || len(d.Arguments) > l.MaxByteStringBytes-currentArgs {
		b.truncated = true
		return
	}
	// Overflow-safe aggregate check: avail never goes negative.
	avail := l.MaxBytes - (b.bytes - replaced)
	for _, n := range []int{len(d.ProviderCallID), len(d.Name), len(d.Arguments)} {
		if n > avail {
			b.truncated = true
			return
		}
		avail -= n
	}
	if c == nil {
		c = &provisionalCall{}
		b.items = slices.Insert(b.items, i, &provisionalItem{index: d.ItemIndex, call: c})
	}
	if d.ProviderCallID != "" {
		c.providerCallID = d.ProviderCallID
	}
	if d.Name != "" {
		c.name = d.Name
	}
	c.args = append(c.args, d.Arguments...)
	b.elements += newElems
	b.bytes = l.MaxBytes - avail
}

// empty reports whether b holds no items, usage, active trouble status, or
// truncation flag.
func (b *provisionalBuilder) empty() bool {
	return len(b.items) == 0 && b.usage == nil && b.status == nil && !b.truncated
}

// snapshot returns a freshly allocated, fully detached copy of the cache, or
// nil when b is empty.
func (b *provisionalBuilder) snapshot() *ProvisionalInvocation {
	if b.empty() {
		return nil
	}
	out := &ProvisionalInvocation{Run: b.run, RunID: b.requestID.RunID(), RequestID: b.requestID, Truncated: b.truncated}
	if len(b.items) > 0 {
		out.Items = make([]ProvisionalItem, len(b.items))
		for i, it := range b.items {
			item := ProvisionalItem{ItemIndex: it.index}
			if it.content != nil {
				parts := make([]ProvisionalTextPart, len(it.content.parts))
				for j, p := range it.content.parts {
					parts[j] = ProvisionalTextPart{PartIndex: p.index, Text: p.text.String()}
				}
				item.Content = &ProvisionalContent{Kind: it.content.kind, Parts: parts}
			} else {
				item.Call = &ProvisionalCall{ProviderCallID: it.call.providerCallID, Name: it.call.name, Arguments: bytes.Clone(it.call.args)}
			}
			out.Items[i] = item
		}
	}
	if b.usage != nil {
		u := b.usage.Clone()
		out.Usage = &u
	}
	if b.status != nil {
		s := b.status.Clone()
		out.Status = &s
	}
	return out
}
