package prompt_test

import (
	"testing"

	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
)

// TestBuiltInAssemblersAdmitOwnSourceLessGuidance pins the claim contract of the
// four source-less built-in assemblers: a configured source, the assembler's own
// provenance and tier, and no SourceID.
func TestBuiltInAssemblersAdmitOwnSourceLessGuidance(t *testing.T) {
	user, project := session.InstructionTrustTierUser, session.InstructionTrustTierProject
	for _, tc := range []struct {
		name       string
		provenance string
		tier       session.InstructionTrustTier
		live       prompt.InstructionAssembler
		noSource   prompt.InstructionAssembler
		otherTier  prompt.InstructionAssembler // live assembler stamped with a different tier; nil when the tier is fixed
	}{
		{
			"rules", prompt.InstructionProvenanceRules, project,
			prompt.RulesAssembler{Src: fakeRulesSource{}, TrustTier: project},
			prompt.RulesAssembler{TrustTier: project},
			prompt.RulesAssembler{Src: fakeRulesSource{}, TrustTier: user},
		},
		{
			"soul", prompt.InstructionProvenanceSoul, project,
			prompt.SoulAssembler{Src: fakeSoulSource{}, TrustTier: project},
			prompt.SoulAssembler{TrustTier: project},
			prompt.SoulAssembler{Src: fakeSoulSource{}, TrustTier: user},
		},
		{
			"memory", prompt.InstructionProvenanceMemory, user,
			prompt.MemoryIndexAssembler{Src: fakeIndexSource{}},
			prompt.MemoryIndexAssembler{},
			nil,
		},
		{
			"operator_profile", prompt.InstructionProvenanceUserModel, user,
			prompt.OperatorProfileAssembler{Src: scriptedOperatorProfile{}},
			prompt.OperatorProfileAssembler{},
			nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			match := session.InstructionMeta{Provenance: tc.provenance, TrustTier: tc.tier}
			sourced := match
			sourced.SourceID = "ws@1"
			scoped := match
			scoped.Scope = "pkg"
			wrongProvenance := match
			wrongProvenance.Provenance = prompt.InstructionProvenanceCustom
			wrongTier := match
			wrongTier.TrustTier = session.InstructionTrustTierUnknown

			check := func(label string, a prompt.InstructionAssembler, meta session.InstructionMeta, want bool) {
				t.Helper()
				if got := prompt.AdmitInstructionSource(a, meta); got != want {
					t.Errorf("%s: AdmitInstructionSource = %v, want %v", label, got, want)
				}
				// Built-in source-less provenances must be claimed; sourced
				// metadata likewise. Custom provenance is the only kept-unclaimed
				// source-less case.
				wantInitial := want || (meta.SourceID == "" && meta.Provenance == prompt.InstructionProvenanceCustom)
				if got := prompt.AdmitInitialInstruction(a, meta); got != wantInitial {
					t.Errorf("%s: AdmitInitialInstruction = %v, want %v", label, got, wantInitial)
				}
			}
			check("match", tc.live, match, true)
			check("nil source", tc.noSource, match, false)
			check("sourced", tc.live, sourced, false)
			check("scoped", tc.live, scoped, false)
			check("wrong provenance", tc.live, wrongProvenance, false)
			check("wrong tier", tc.live, wrongTier, false)
			if tc.otherTier != nil {
				check("assembler tier differs", tc.otherTier, match, false)
			}

			// MultiAssembler delegation: present, removed, and nil-source contributors.
			check("multi present", prompt.NewMultiAssembler(tc.live), match, true)
			check("multi nested present", prompt.NewMultiAssembler(prompt.NewMultiAssembler(), tc.live), match, true)
			check("multi removed", prompt.NewMultiAssembler(), match, false)
			check("multi nil source", prompt.NewMultiAssembler(tc.noSource), match, false)
			if tc.otherTier != nil {
				check("multi tier differs", prompt.NewMultiAssembler(tc.otherTier), match, false)
			}
		})
	}
}
