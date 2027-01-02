package modelrequest

import (
	"errors"
	"fmt"
	"iter"
	"slices"

	"github.com/stacklok/mecatl/kernel/codec"
	"github.com/stacklok/mecatl/kernel/modelrequest/format"
	"github.com/stacklok/mecatl/kernel/session"
	sessionformat "github.com/stacklok/mecatl/kernel/session/format"
	sessionid "github.com/stacklok/mecatl/kernel/session/id"
)

// ErrIncompatiblePrivateReplay reports that retained history contains a
// ResponseItem.Private envelope matched by no ParametersV1.PrivateReplay
// selector while ParametersV1.OmitUnmatchedPrivate is false.
var ErrIncompatiblePrivateReplay = errors.New("unmatched private provider replay data")

// Source is the constructor's finite, immutable, internally consistent record
// source. All records and the active run belong to SessionID. Records is repeatable
// and agrees with RecordCount/RecordAt; indexing is O(1). Borrowed backing must stay
// stable throughout Construct. Implementations are trusted in-process readers, not
// hostile executable inputs. Session Snapshot and CommitView implement Source;
// neither an implementation nor construction grants acceptance or execution authority.
type Source interface {
	SessionID() sessionid.SessionID
	ActiveRun() session.RunID
	RecordCount() int
	RecordAt(int) session.RecordView
	Records() iter.Seq[session.RecordView]
}

// Construct builds an owned chronological-v1 logical request and detached recipe
// from exactly the captured source, including preparation preceding a proposed
// request. Adjacent text within each content sequence is joined byte-for-byte;
// media, message, instruction-block and assistant-item boundaries are preserved.
// It derives the run from source, never mutable Session state. Idle,
// pending-model, unsettled-tool and unscoped sources fail. Retained
// ResponseItem.Private envelopes that match no PrivateReplay selector fail with
// ErrIncompatiblePrivateReplay unless parameters.OmitUnmatchedPrivate is true.
// Limits govern parameters and projected output, not unrelated history. Output
// limits are checked during final encoding, after projection; they do not bound
// peak construction memory. Parameters must remain stable for the call. No
// retrieval or invocation occurs. Failure returns zero, never a usable partial
// request or recipe.
func Construct(source Source, parameters format.ParametersV1, limits codec.Limits) (ConstructionResult, error) {
	if err := codec.Check(parameters, limits); err != nil {
		return ConstructionResult{}, err
	}
	if err := checkSource(source); err != nil {
		return ConstructionResult{}, err
	}
	selection, err := selectChronological(source)
	if err != nil {
		return ConstructionResult{}, err
	}
	return selection.build(parameters, limits)
}

// ConstructWithPolicy is Construct with parameters chosen after a single scan of
// source. resolve receives the active ModelBinding and the distinct
// PrivateReplaySelector metadata tuples of retained ResponseItem.Private
// envelopes, in first-seen order (Data is never exposed); observed is empty when
// none exist and is owned by resolve. resolve must not retain target beyond the
// call. Its result is detached, checked against limits like Construct's
// parameters and recorded verbatim in the recipe, so Reconstruct needs no
// resolver. Duplicate selectors are preserved, not canonicalized. A nil resolve
// fails; a resolve error is returned wrapped (errors.Is/As work) with a zero
// result. Other semantics and errors match Construct.
func ConstructWithPolicy(
	source Source,
	resolve func(target session.ModelBindingView, observed []format.PrivateReplaySelector) (format.ParametersV1, error),
	limits codec.Limits,
) (ConstructionResult, error) {
	if resolve == nil {
		return ConstructionResult{}, errors.New("model request requires a private replay policy resolver")
	}
	if _, err := codec.NewBudget(limits); err != nil {
		return ConstructionResult{}, err
	}
	if err := checkSource(source); err != nil {
		return ConstructionResult{}, err
	}
	selection, err := selectChronological(source)
	if err != nil {
		return ConstructionResult{}, err
	}
	parameters, err := resolve(selection.binding, slices.Clone(selection.observed))
	if err != nil {
		return ConstructionResult{}, fmt.Errorf("resolve model request policy: %w", err)
	}
	parameters = parameters.Clone()
	if err := codec.Check(parameters, limits); err != nil {
		return ConstructionResult{}, err
	}
	return selection.build(parameters, limits)
}

// --- Package-internal caller surface ---

// chronologicalSelection indexes associations only, retaining immutable views,
// not payload copies or a second lifecycle aggregate. Its space is source-bounded.
type chronologicalSelection struct {
	source       Source
	parameters   format.ParametersV1
	root         session.RootInstructionsView
	user         session.UserInstructionsView
	binding      session.ModelBindingView
	catalog      session.ToolCatalogView
	inputs       map[session.UserInputID]session.UserInputView
	origins      map[session.ModelRequestID]session.ModelBindingView
	dispositions map[session.RequestedCallID]session.ToolDispositionView
	invoked      map[session.RequestedCallID]bool
	bulk         map[session.RunID]bool
	// observed lists distinct envelope metadata tuples of all responses, in
	// first-seen order; it is bounded by distinct bindings and kinds, not calls.
	observed []format.PrivateReplaySelector
}

// inputParts resolves a selected whole submission without copying siblings.
// Mid-conversation PromptInstructions contributions project chronologically into
// Conversation inside <supplemental-instructions> rather than mutating the top
// RootInstructions/UserInstructions fields, preserving prompt-cache prefix
// stability across turns.
func (s *chronologicalSelection) inputParts(v session.InputItemView) (session.ContentPartList, string, error) {
	if id, ok := v.UserInputID(); ok {
		input, found := s.inputs[id]
		if !found {
			return session.ContentPartList{}, "", errors.New("selected input is missing")
		}
		return input.Parts(), "", nil
	}
	inline, ok := v.Inline()
	if !ok {
		return session.ContentPartList{}, "", errors.New("selected input has no content branch")
	}
	if inline.Purpose() == sessionformat.PromptInstructions {
		return inline.Parts(), "supplemental-instructions", nil
	}
	return inline.Parts(), "supplemental-context", nil
}

// privateItem resolves one item's envelope against the selectors using the
// originating ModelBinding's route, API flavor, and model; ok=false with nil
// error means none or authorized omission.
func (s *chronologicalSelection) privateItem(request session.ModelRequestID, item session.ResponseItemView) (session.OpaqueProviderDataView, bool, error) {
	p, ok := item.Private()
	if !ok {
		return session.OpaqueProviderDataView{}, false, nil
	}
	origin := s.origins[request]
	for _, selector := range s.parameters.PrivateReplay {
		if selector.SourceRoute == origin.Route() && selector.SourceAPIFlavor == origin.APIFlavor() && selector.SourceModel == origin.Model() && selector.Adapter == p.Adapter() && selector.Kind == p.Kind() && selector.Version == p.Version() {
			return p, true, nil
		}
	}
	if s.parameters.OmitUnmatchedPrivate {
		return session.OpaqueProviderDataView{}, false, nil
	}
	return session.OpaqueProviderDataView{}, false, ErrIncompatiblePrivateReplay
}

// --- File-private helpers ---

func checkSource(source Source) error {
	if source == nil || source.SessionID() == (sessionid.SessionID{}) || source.ActiveRun() == (session.RunID{}) || source.ActiveRun().SessionID() != source.SessionID() {
		return errors.New("model request requires a scoped active source")
	}
	return nil
}

// build binds checked parameters to the selection, then projects and finalizes.
func (s *chronologicalSelection) build(parameters format.ParametersV1, limits codec.Limits) (ConstructionResult, error) {
	s.parameters = parameters
	request, err := s.project()
	if err != nil {
		return ConstructionResult{}, err
	}
	built, err := finalizeConstruction(request, parameters, limits)
	if err != nil {
		return ConstructionResult{}, err
	}
	built.route = s.binding.Route()
	return built, nil
}

// selectChronological scans source once. Parameters are bound later by build.
func selectChronological(source Source) (chronologicalSelection, error) {
	s := chronologicalSelection{source: source,
		inputs:       make(map[session.UserInputID]session.UserInputView),
		origins:      make(map[session.ModelRequestID]session.ModelBindingView),
		dispositions: make(map[session.RequestedCallID]session.ToolDispositionView),
		invoked:      make(map[session.RequestedCallID]bool), bulk: make(map[session.RunID]bool)}
	pending := make(map[session.ModelRequestID]bool)
	var seen map[format.PrivateReplaySelector]struct{}
	for r := range source.Records() {
		switch r.Kind() {
		case sessionformat.KindRootInstructions:
			s.root, _ = r.RootInstructions()
		case sessionformat.KindUserInstructions:
			s.user, _ = r.UserInstructions()
		case sessionformat.KindModelBinding:
			s.binding, _ = r.ModelBinding()
		case sessionformat.KindToolCatalog:
			s.catalog, _ = r.ToolCatalog()
		case sessionformat.KindUserInput:
			v, _ := r.UserInput()
			s.inputs[v.ID()] = v
		case sessionformat.KindModelRequest:
			v, _ := r.ModelRequest()
			s.origins[v.ID()] = s.binding
			pending[v.ID()] = true
		case sessionformat.KindModelResponse:
			v, _ := r.ModelResponse()
			delete(pending, v.RequestID())
			observeResponsePrivate(s.origins[v.RequestID()], v, &seen, &s.observed)
		case sessionformat.KindInvocationFailure:
			v, _ := r.InvocationFailure()
			delete(pending, v.RequestID())
		case sessionformat.KindToolInvocation:
			v, _ := r.ToolInvocation()
			s.invoked[v.CallID()] = true
		case sessionformat.KindToolDisposition:
			v, _ := r.ToolDisposition()
			s.dispositions[v.CallID()] = v
		case sessionformat.KindRunEnded:
			v, _ := r.RunEnded()
			s.bulk[v.RunID()] = v.BulkToolCloseout()
			for id := range pending {
				if id.RunID() == v.RunID() {
					delete(pending, id)
				}
			}
		}
	}
	if len(pending) != 0 || s.binding.APIFlavor() == "" || s.binding.Model() == "" {
		return chronologicalSelection{}, errors.New("model request source is pending or has no binding")
	}
	return s, nil
}

// observeResponsePrivate appends v's unseen envelope metadata tuples to
// observed, never reading Data.
func observeResponsePrivate(origin session.ModelBindingView, v session.ModelResponseView, seen *map[format.PrivateReplaySelector]struct{}, observed *[]format.PrivateReplaySelector) {
	for i := 0; i < v.Items().Len(); i++ {
		p, ok := v.Items().At(i).Private()
		if !ok {
			continue
		}
		tuple := format.PrivateReplaySelector{
			SourceRoute:     origin.Route(),
			SourceAPIFlavor: origin.APIFlavor(),
			SourceModel:     origin.Model(),
			Adapter:         p.Adapter(),
			Kind:            p.Kind(),
			Version:         p.Version(),
		}
		if _, dup := (*seen)[tuple]; dup {
			continue
		}
		if *seen == nil {
			*seen = make(map[format.PrivateReplaySelector]struct{})
		}
		(*seen)[tuple] = struct{}{}
		*observed = append(*observed, tuple)
	}
}
