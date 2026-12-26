package session

import (
	"errors"
	"reflect"
	"testing"

	"github.com/stacklok/mecatl/engine/kernel/codec"
	sessionformat "github.com/stacklok/mecatl/engine/kernel/session/format"
)

func TestContentTextRecordOwnership(t *testing.T) {
	for _, text := range []string{"", " exact e\u0301\r\n尾 "} {
		t.Run(text, func(t *testing.T) {
			s, limits := internalFixture(t)
			scope := s.Snapshot().SessionID()
			run := RunID{sessionID: scope, ordinal: 1}
			input := UserInputID{runID: run, ordinal: 1}
			callerText := text
			parts := []ContentPart{{Text: &callerText}}
			source := ContentSource{Description: "retained"}
			created, err := newCreatedRecord(Created{}, limits)
			if err != nil {
				t.Fatal(err)
			}
			started, err := newRunStartedRecord(RunStarted{ID: run.ordinal}, limits)
			if err != nil {
				t.Fatal(err)
			}
			authored, err := newUserInputRecord(UserInput{Parts: parts}, input, limits)
			if err != nil {
				t.Fatal(err)
			}
			instructions, err := newRootInstructionsRecord(RootInstructions{Blocks: []InstructionBlock{{Key: "harness/core", Parts: parts, Source: source}}}, limits)
			if err != nil {
				t.Fatal(err)
			}
			effective, err := newEffectiveInputRecord(EffectiveInput{Inputs: []InputItem{{Inline: &AttributedInput{Actor: "harness", Purpose: PromptContext, Parts: parts, Source: source}}}}, run, limits)
			if err != nil {
				t.Fatal(err)
			}
			callerText = "mutated after record construction"
			if effective.effective.Inputs[0].Inline.Parts[0].Text == &callerText || *effective.effective.Inputs[0].Inline.Parts[0].Text != text {
				t.Fatal("record backing retained caller text pointer")
			}
			internalApply(t, s, created, started, authored, instructions, effective)
			view := s.Snapshot()
			inputView, _ := view.UserInputByID(input)
			instructionView, _ := view.RootInstructions()
			effectiveView, _ := view.RecordAt(4).EffectiveInput()
			inline, _ := effectiveView.Inputs().At(0).Inline()
			for _, part := range []ContentPartView{inputView.Parts().At(0), instructionView.Blocks().At(0).Parts().At(0), inline.Parts().At(0)} {
				if got, ok := part.Text(); !ok || got != text {
					t.Fatalf("record/admission text = %q, %t; want %q", got, ok, text)
				}
			}
			export, err := codec.Decode[sessionformat.EffectiveInput](view.RecordAt(4).MutableClone().Payload, limits)
			if err != nil {
				t.Fatal(err)
			}
			clone := export.Clone()
			*export.Inputs[0].Inline.Parts[0].Text = "mutated export"
			if *clone.Inputs[0].Inline.Parts[0].Text != text {
				t.Fatal("replay export clone shared text pointer")
			}
			if got, _ := inline.Parts().At(0).Text(); got != text {
				t.Fatal("replay export changed pinned text")
			}
		})
	}
}

func TestContentTextBudgetBeforeEncoding(t *testing.T) {
	s, limits := internalFixture(t)
	id := UserInputID{runID: RunID{sessionID: s.Snapshot().SessionID(), ordinal: 1}, ordinal: 1}
	input := UserInput{ID: id.ordinal, Parts: make([]ContentPart, 8)}
	for i := range input.Parts {
		input.Parts[i].Text = new("")
	}
	if _, err := newUserInputRecord(input, id, limits); err != nil {
		t.Fatalf("positive control: %v", err)
	}
	large := UserInput{ID: id.ordinal, Parts: make([]ContentPart, 4096)}
	for i := range large.Parts {
		large.Parts[i].Text = new("")
	}
	for _, axis := range []string{"nodes", "bytes"} {
		t.Run(axis, func(t *testing.T) {
			for _, tc := range []struct {
				name  string
				value UserInput
			}{
				{"small", input},
				{"large", large},
			} {
				bounded := limits
				if len(tc.value.Parts) > bounded.MaxArrayElements {
					bounded.MaxArrayElements = len(tc.value.Parts)
					bounded.MaxCollectionElements = 2 * len(tc.value.Parts)
				}
				if axis == "nodes" {
					bounded.MaxNodes = len(tc.value.Parts)
				} else {
					bounded.MaxBytes = 9 * len(tc.value.Parts)
				}
				var record *materializedRecord
				var err error
				if got := allocatedRejectionBytes(func() {
					record, err = newUserInputRecord(tc.value, id, bounded)
				}); got > maxRejectionAllocBytes {
					t.Fatalf("%s text-pointer rejection allocated %d bytes/op", tc.name, got)
				}
				if !errors.Is(err, codec.ErrLimitExceeded) || record != nil {
					t.Fatalf("%s bounded failure: %#v, %v", tc.name, record, err)
				}
			}
		})
	}
}

func TestContentBranchAdmissionIsAtomic(t *testing.T) {
	s, _ := internalFixture(t)
	b, err := s.BeginCommit()
	if err != nil {
		t.Fatal(err)
	}
	if err := b.Create(); err != nil {
		t.Fatal(err)
	}
	run, err := b.StartRun()
	if err != nil {
		t.Fatal(err)
	}
	before := s.Snapshot()
	for _, part := range []ContentPart{{}, {Text: new(""), Media: &Media{Kind: MediaKindImage, Source: MediaSourceRemote, RemoteURI: "urn:a"}}} {
		parts := []ContentPart{part}
		count := len(b.records)
		if id, err := b.AddUserInput(run, UserInput{Parts: parts}); !errors.Is(err, codec.ErrInvalidData) || id != (UserInputID{}) {
			t.Fatalf("invalid user content: %v, %v", id, err)
		}
		if err := b.ReplaceRootInstructions(run.sessionID, RootInstructions{Blocks: []InstructionBlock{{Key: "harness/core", Parts: parts, Source: ContentSource{Description: "source"}}}}); !errors.Is(err, codec.ErrInvalidData) {
			t.Fatalf("invalid instructions: %v", err)
		}
		if err := b.AddEffectiveInput(run, EffectiveInput{Inputs: []InputItem{{Inline: &AttributedInput{Actor: "harness", Purpose: PromptContext, Parts: parts, Source: ContentSource{Description: "source"}}}}}); !errors.Is(err, codec.ErrInvalidData) {
			t.Fatalf("invalid effective input: %v", err)
		}
		if len(b.records) != count || !reflect.DeepEqual(before, s.Snapshot()) {
			t.Fatal("invalid branches changed staged records or accepted state")
		}
	}
	id, err := b.AddUserInput(run, UserInput{Parts: []ContentPart{{Text: new("")}}})
	if err != nil || id.ordinal != 1 {
		t.Fatalf("rejection consumed input ordinal: %v, %v", id, err)
	}
	if err := b.Discard(); err != nil {
		t.Fatal(err)
	}
}
