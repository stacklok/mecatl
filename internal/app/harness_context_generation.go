package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"maps"

	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/serverkit/server"
)

type harnessGeneration struct {
	resolver *harnessCommandResolver
	entry    *commandBindingEntry
}

func (g harnessGeneration) borrow() (func(), error) {
	g.resolver.mu.Lock()
	defer g.resolver.mu.Unlock()
	// Retirement bars resolver-level borrows, but the engine holding this
	// generation's owner lease may continue using it while that lease drains.
	if g.entry.refs == 0 || g.entry.binding == nil {
		return nil, fmt.Errorf("harness source generation is retired")
	}
	g.entry.refs++
	return g.resolver.release(g.entry), nil
}

func retainHarnessGeneration(cfg Config) (func() error, error) {
	generation, ok := cfg.harnessInstructions.(generationInstructions)
	if !ok {
		return nil, nil
	}
	release, err := generation.borrow()
	if err != nil {
		return nil, err
	}
	return func() error {
		release()
		return nil
	}, nil
}

type generationCommands struct {
	harnessGeneration
	source server.CommandSourceBinding
}

func (g generationCommands) List(ctx context.Context) ([]prompt.Command, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	defer release()
	return g.source.List(ctx)
}
func (g generationCommands) Expand(ctx context.Context, input string) (string, bool, error) {
	release, err := g.borrow()
	if err != nil {
		return input, false, err
	}
	defer release()
	return g.source.Expand(ctx, input)
}

type generationInstructions struct {
	harnessGeneration
	source prompt.InstructionAssembler
	// filterSource retains every selected root when a multi-contributor
	// source is split for per-run caching.
	filterSource  prompt.InstructionAssembler
	executionRoot string
}

func (g generationInstructions) TargetScoped() bool {
	return prompt.HasScopedDiscovery(g.source)
}

func (g generationInstructions) BindRun() prompt.InstructionAssembler {
	g.source = prompt.BindRun(g.source)
	return g
}

// AdmitPersistedInstruction fails closed on a retired generation; otherwise it
// admits metadata of a currently selected root.
func (g generationInstructions) AdmitPersistedInstruction(meta session.InstructionMeta) bool {
	release, err := g.borrow()
	if err != nil {
		return false
	}
	defer release()
	bound, _ := bindInstructionRoots(g.source)
	return prompt.AdmitInstructionSource(bound, meta)
}

func (g generationInstructions) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	defer release()
	return prompt.AssembleItems(ctx, g.bind(state), state, maxContentBytes)
}

func (g generationInstructions) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	defer release()
	return prompt.DiscoverScopeItems(ctx, g.bind(state), directories, state, maxContentBytes)
}

// bind returns the generation-bound source and restricts state to entries of
// the selected roots.
func (g generationInstructions) bind(state *session.InstructionSnapshot) prompt.InstructionAssembler {
	bound, selected := bindInstructionRoots(g.source)
	if g.filterSource != nil {
		_, selected = bindInstructionRoots(g.filterSource)
	}
	if state != nil {
		maps.DeleteFunc(state.Entries, func(key session.InstructionKey, _ session.InstructionEntry) bool {
			return !selected[key.SourceID]
		})
	}
	return bound
}

// bindInstructionRoots hashes each selected root's (registration, SourceID,
// ExecPrefix) tuple so neither session IDs nor backend paths enter the logical
// manifest or model-facing scope metadata. Hashing only the source identity
// keeps SourceID stable across same-session close/resume, cold restarts, and
// multi-generation forks while distinguishing changed or replaced sources.
func bindInstructionRoots(a prompt.InstructionAssembler) (prompt.InstructionAssembler, map[string]bool) {
	selected := make(map[string]bool)
	var bind func(prompt.InstructionAssembler, HarnessSourceID) prompt.InstructionAssembler
	bind = func(source prompt.InstructionAssembler, registration HarnessSourceID) prompt.InstructionAssembler {
		switch v := source.(type) {
		case prompt.RootAssembler:
			if v.Source != nil && v.SourceID != "" {
				digest := sha256.Sum256([]byte(string(registration) + "\x00" + v.SourceID + "\x00" + string(v.ExecPrefix)))
				v.SourceID = "binding:" + hex.EncodeToString(digest[:16])
				selected[v.SourceID] = true
			}
			return v
		case *prompt.RootAssembler:
			if v != nil {
				return bind(*v, registration)
			}
		case prompt.MultiAssembler:
			children := make([]prompt.InstructionAssembler, len(v.Assemblers))
			for i, child := range v.Assemblers {
				children[i] = bind(child, registration)
			}
			return prompt.MultiAssembler{Assemblers: children}
		case *prompt.MultiAssembler:
			if v != nil {
				return bind(*v, registration)
			}
		case fixedInstructionAssembler:
			selected[v.itemSourceID()] = true
			v.inner = bind(v.inner, v.id)
			return v
		case policyInstructionAssembler:
			children := make([]prompt.InstructionAssembler, len(v.sources))
			for i, child := range v.sources {
				children[i] = bind(child, registration)
			}
			v.sources = children
			return v
		}
		return source
	}
	return bind(a, ""), selected
}

type childUnmappedInstructions struct{ source prompt.InstructionAssembler }

// TargetScoped is false: an unmapped child never discovers or admits nested
// guidance.
func (childUnmappedInstructions) TargetScoped() bool { return false }

// DiscoverScopes discovers nothing; it exists so the root guidance this child
// keeps stays claimable through AdmitPersistedInstruction.
func (childUnmappedInstructions) DiscoverScopes(context.Context, []session.ExecPath, *session.InstructionSnapshot, int) ([]prompt.InstructionItem, error) {
	return nil, nil
}

func (g childUnmappedInstructions) BindRun() prompt.InstructionAssembler {
	return childUnmappedInstructions{source: prompt.BindRun(g.source)}
}

// AdmitPersistedInstruction admits only the source's root (".") guidance,
// which an unmapped child keeps; nested scopes are never admitted.
func (g childUnmappedInstructions) AdmitPersistedInstruction(meta session.InstructionMeta) bool {
	return meta.Scope == "." && prompt.AdmitInstructionSource(g.source, meta)
}

func (g childUnmappedInstructions) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	// Retain examined source-relative ancestors, but do not project paths
	// visited only by the parent into an unmapped child workspace.
	if state != nil {
		state.VisitedScopes = map[session.ExecPath]struct{}{".": {}}
	}
	items, err := prompt.AssembleItems(ctx, g.source, state, maxContentBytes)
	items = append(items, prompt.InstructionItem{
		Provenance: prompt.InstructionProvenanceProject,
		TrustTier:  session.InstructionTrustTierUser,
		Body:       "Project instructions: child workspace scope mapping unavailable; nested guidance is not automatically loaded. Selected root guidance remains available; ordinary tools remain available.",
		Meta:       session.InstructionMeta{NoticeKind: session.InstructionNoticeUnmapped, Provenance: prompt.InstructionProvenanceProject},
	})
	return items, err
}

// childGenerationInstructions keeps the admitted parent's source generation
// alive.
type childGenerationInstructions struct {
	generationInstructions
}

func (g childGenerationInstructions) BindRun() prompt.InstructionAssembler {
	return childGenerationInstructions{generationInstructions: g.generationInstructions.BindRun().(generationInstructions)}
}

func (g childGenerationInstructions) Assemble(ctx context.Context, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, release)
	return g.generationInstructions.Assemble(ctx, state, maxContentBytes)
}

func (g childGenerationInstructions) DiscoverScopes(ctx context.Context, directories []session.ExecPath, state *session.InstructionSnapshot, maxContentBytes int) ([]prompt.InstructionItem, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	context.AfterFunc(ctx, release)
	return g.generationInstructions.DiscoverScopes(ctx, directories, state, maxContentBytes)
}

type generationSkills struct {
	harnessGeneration
	source tool.SkillSource
}

func (g generationSkills) ListSkills(ctx context.Context) ([]tool.SkillMeta, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	defer release()
	return g.source.ListSkills(ctx)
}
func (g generationSkills) SkillBody(ctx context.Context, name string) (string, error) {
	release, err := g.borrow()
	if err != nil {
		return "", err
	}
	defer release()
	return g.source.SkillBody(ctx, name)
}
func (g generationSkills) ListSkillAssets(ctx context.Context, name string) ([]tool.SkillAsset, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	defer release()
	return g.source.ListSkillAssets(ctx, name)
}
func (g generationSkills) ReadSkillAsset(ctx context.Context, name, asset string) ([]byte, error) {
	release, err := g.borrow()
	if err != nil {
		return nil, err
	}
	defer release()
	return g.source.ReadSkillAsset(ctx, name, asset)
}
