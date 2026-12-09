package permconfig

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/engine/adapter/memfs"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/internal/adapter/slogdiag"
)

func TestADR_0369_Scenario1_AliasGrammar(t *testing.T) {
	cfg, err := parseYAML([]byte(`models:
  aliases:
    scalar: opaque/model:id
    model-only:
      model: opaque/default-provider-model
    model-with-effort:
      model: google/gemini-4-neon
      effort: XHigh
    model-auto:
      model: google/gemini-4-neon
      effort: auto
    pair:
      provider: anthropic
      model: opaque model id
    pair-with-effort:
      provider: anthropic
      model: claude-opus-5-5
      effort: max
`))
	if err != nil {
		t.Fatalf("parse valid aliases: %v", err)
	}
	if got := cfg.Models.Aliases["scalar"]; got != (ModelAliasTarget{Model: "opaque/model:id"}) {
		t.Fatalf("scalar alias = %+v", got)
	}
	if got := cfg.Models.Aliases["model-only"]; got != (ModelAliasTarget{Model: "opaque/default-provider-model"}) {
		t.Fatalf("model-only alias = %+v", got)
	}
	if got := cfg.Models.Aliases["model-with-effort"]; got != (ModelAliasTarget{Model: "google/gemini-4-neon", Effort: "xhigh"}) {
		t.Fatalf("model-with-effort alias = %+v", got)
	}
	if got := cfg.Models.Aliases["model-auto"]; got != (ModelAliasTarget{Model: "google/gemini-4-neon", Effort: "auto"}) {
		t.Fatalf("model-auto alias = %+v", got)
	}
	if got := cfg.Models.Aliases["pair"]; got != (ModelAliasTarget{Provider: "anthropic", Model: "opaque model id"}) {
		t.Fatalf("pair alias = %+v", got)
	}
	if got := cfg.Models.Aliases["pair-with-effort"]; got != (ModelAliasTarget{Provider: "anthropic", Model: "claude-opus-5-5", Effort: "max"}) {
		t.Fatalf("pair-with-effort alias = %+v", got)
	}

	for _, body := range []string{
		"pair: {}",
		"pair: {provider: anthropic}",
		"pair: {provider: '', model: opaque}",
		"pair: {provider: anthropic, model: ''}",
		"pair: {model: opaque, effort: ''}",
		"pair: {model: opaque, effort: ~}",
		"pair: {model: opaque, effort: turbo}",
		"pair: {model: opaque, effort: [high]}",
		"pair: {provider: anthropic, model: opaque, extra: nope}",
		"pair: [anthropic, opaque]",
	} {
		t.Run(body, func(t *testing.T) {
			if _, err := parseYAML([]byte("models:\n  aliases:\n    " + body + "\n")); err == nil {
				t.Fatal("malformed alias accepted")
			}
		})
	}
}

func TestProjectModelsOpaqueWarning(t *testing.T) {
	for _, trust := range []bool{false, true} {
		t.Run(map[bool]string{false: "untrusted", true: "trusted"}[trust], func(t *testing.T) {
			var logs bytes.Buffer
			r := newWithEnv(Options{Conventional: true, TrustProject: trust, Diagnostics: slogdiag.New(&logs, false, port.LevelDebug)}, fakeEnv())
			ws := &countingWS{Workspace: memfs.NewWorkspace("/repo")}
			const opaque = `models:
  this is not a known models key:
    malformed: [still, ignored]
permissions:
  deny: [Shell]
`
			ws.seed(t, projectFileMecatl, opaque)
			rules := r.Resolve(context.Background(), ws)
			if len(rules) == 0 {
				t.Fatal("whole-document decoding lost valid sibling permissions")
			}
			log := logs.String()
			if got := strings.Count(log, "IGNORING project-tier models block"); got != 1 {
				t.Fatalf("models warning count = %d, log=%s", got, log)
			}
			if strings.Contains(log, "this is not a known models key") || strings.Contains(log, "malformed") {
				t.Fatalf("warning leaked ignored model values: %s", log)
			}
		})
	}

	var logs bytes.Buffer
	r := newWithEnv(Options{ExplicitFiles: []string{"/operator.yaml"}, Diagnostics: slogdiag.New(&logs, false, port.LevelDebug)}, envWithExplicit("/operator.yaml", "models:\n  allowlist: [legacy]\n"))
	if r.OperatorModelPolicy() == nil {
		t.Fatal("operator allowlist no longer parses")
	}
	if got := strings.Count(logs.String(), "models.allowlist has no effect"); got != 1 {
		t.Fatalf("operator allowlist warning count = %d, log=%s", got, logs.String())
	}
}
