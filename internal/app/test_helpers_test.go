package app

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/learning"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/adapter/skillstore"
)

func isolateConfig(t testing.TB, cfg Config) Config {
	t.Helper()
	if cfg.UserModelDir == "" {
		cfg.UserModelDir = t.TempDir()
	}
	// The identity broker's audit records would otherwise go to the test's
	// standard output.
	if cfg.IdentityBroker && cfg.IdentityBrokerAuditFile == "" {
		cfg.IdentityBrokerAuditFile = filepath.Join(t.TempDir(), "audit.jsonl")
	}
	return cfg
}

//nolint:revive // Test helpers conventionally keep testing.TB first.
func buildIsolated(t testing.TB, ctx context.Context, cfg Config) (*Built, error) {
	t.Helper()
	return Build(ctx, isolateConfig(t, cfg))
}

// withInertEnforcingChecker declares an enforcing guardrails checker whose
// only rule matches no tool, so an auto deployment is admissible without the
// checker reviewing (or consuming mock turns for) the test's own calls.
func withInertEnforcingChecker(cfg Config) Config {
	cfg.GuardrailsDisabled = false
	cfg.GuardrailsModel = "mock-checker"
	cfg.GuardrailsRules = []GuardrailRule{{Match: "NoSuchTool_inert_checker_rule", Mode: "block"}}
	return cfg
}

// postureSessionMode is the default session mode a deployment at posture p
// creates, so a posture-parameterized test can run its session in that mode.
func postureSessionMode(p Posture) session.PermissionMode {
	mode, _ := postureToSessionModes(p)
	return mode
}

func TestBuildIsolatedIgnoresAmbientUserModel(t *testing.T) {
	xdg := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", xdg)
	repository, err := skillstore.New(filepath.Join(xdg, "mecatl", userModelSubdir, "learned-skills"))
	if err != nil {
		t.Fatal(err)
	}
	activateCompositionSkill(t, repository, learning.SkillPartition{Principal: reflectionPrincipal(nil)}, "ambient-poison", "must not be loaded")

	built, err := buildIsolated(t, t.Context(), Config{Workspace: t.TempDir(), UseMock: true, NoSoul: true})
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	if hasCompositionSkill(built.Service.ListSkills(t.Context()), "ambient-poison") {
		t.Fatal("isolated Build fixture loaded a learned skill from ambient XDG config")
	}
}

func TestBuildIsolatedPreservesExplicitUserModelDir(t *testing.T) {
	userModelDir := t.TempDir()
	repository, err := skillstore.New(filepath.Join(userModelDir, "learned-skills"))
	if err != nil {
		t.Fatal(err)
	}
	activateCompositionSkill(t, repository, learning.SkillPartition{Principal: reflectionPrincipal(nil)}, "explicit-fixture", "must be loaded")

	built, err := buildIsolated(t, t.Context(), Config{
		Workspace: t.TempDir(), UseMock: true, NoSoul: true,
		UserModelDir: userModelDir, MockProvider: mockllm.New(),
	})
	if err != nil {
		t.Fatal(err)
	}
	defer built.Close()
	if !hasCompositionSkill(built.Service.ListSkills(t.Context()), "explicit-fixture") {
		t.Fatal("isolated Build fixture replaced an explicitly supplied user-model directory")
	}
}
