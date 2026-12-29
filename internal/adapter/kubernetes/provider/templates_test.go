package provider

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/goccy/go-yaml"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func templateFixture(t *testing.T, entries map[string]TemplateRevision, defaultRevision string, capacity ...int) (*Profiles, string) {
	t.Helper()
	limit := 100
	if len(capacity) != 0 {
		limit = capacity[0]
	}
	file := TemplatesFile{Templates: map[string]TemplateDefinition{"go": {Default: defaultRevision, MaxEnvironments: limit, Revisions: entries}}}
	body, err := yaml.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "templates.yaml")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	p, err := LoadTemplates(path)
	if err != nil {
		t.Fatal(err)
	}
	return p, path
}

func fixtureRevision(t *testing.T, spec ProfileSpec) string {
	t.Helper()
	if spec.Capabilities == nil {
		spec.Capabilities = []string{"filesystem", "foreground-command"}
	}
	canonical, err := json.Marshal(spec)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(append([]byte("mecatl/execution-template/v1\x00"), canonical...))
	return "v1-" + hex.EncodeToString(sum[:])
}

func TestExecutionTemplateHistoryAcrossRestart(t *testing.T) {
	oldSpec := testProfiles().current().byName["go"].Spec
	newSpec := oldSpec
	newSpec.Image = strings.Replace(oldSpec.Image, "aaaa", "bbbb", 1)
	oldRev, newRev := fixtureRevision(t, oldSpec), fixtureRevision(t, newSpec)
	old := TemplateRevision{Execution: oldSpec, Display: TemplateDisplay{Name: "Old", Extensions: map[string]map[string]string{"example.com/catalog": {"schema_version": "1", "category": "docs"}}}}
	newer := TemplateRevision{Execution: newSpec}
	initial, _ := templateFixture(t, map[string]TemplateRevision{oldRev: old}, oldRev)
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	owner := kubernetes.Owner{Issuer: "issuer", Subject: "subject"}
	store := NewStore(dyn, "ns", initial)
	a, err := store.EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		ownerHash(owner),
		owner,
		"binding",
		"go",
		oldRev,
		"fp",
		"operation",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	env, err := dyn.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(t.Context(), a.Environment.ID, metav1.GetOptions{})
	if err != nil || textNested(env.Object, "spec", "templateRevision") != oldRev {
		t.Fatalf("allocation lacks exact revision: %v: %v", env, err)
	}
	updated, _ := templateFixture(t, map[string]TemplateRevision{oldRev: {Execution: oldSpec, Deprecated: true, Display: TemplateDisplay{Name: "Renamed"}}, newRev: newer}, newRev)
	if updated.current().capacityLimit["go"] != 100 {
		t.Fatal("template revisions do not share the ID-wide policy capacity")
	}
	oldLoaded, err := environmentRecipe(env)
	if err != nil || oldLoaded.Spec.Image != oldSpec.Image ||
		oldLoaded.Digest != initial.current().revisions["go"][oldRev].Digest {
		t.Fatal("historical recipe changed or was lost after restart")
	}
	if _, ok := updated.selectRevision("go", oldRev); ok {
		t.Fatal("deprecated revision remains selectable")
	}
	store = NewStore(dyn, "ns", updated)
	_, err = store.EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		ownerHash(owner),
		owner,
		"other",
		"go",
		oldRev,
		"fp",
		"operation",
		nil,
	)
	if err == nil {
		t.Fatal("deprecated revision allocated a new environment")
	}
	_, err = store.EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		ownerHash(owner),
		owner,
		"binding",
		"go",
		newRev,
		"fp",
		"operation",
		nil,
	)
	if err == nil {
		t.Fatal("same binding adopted a different revision")
	}
	revoked, _ := templateFixture(t, map[string]TemplateRevision{oldRev: {Execution: oldSpec, Revoked: true}, newRev: newer}, newRev)
	if _, err := revoked.usableRecipe(env); err == nil || !revoked.revoked(env) {
		t.Fatal("revocation did not fence retained definition")
	}
	revokedStore := NewStore(dyn, "ns", revoked)
	_, err = revokedStore.Attach(t.Context(), a.Environment, "client", ownerHash(owner), "binding")
	if err == nil {
		t.Fatal("revoked environment reattached")
	}
	_, err = revokedStore.AcquireRun(
		t.Context(),
		a.Environment,
		"client",
		ownerHash(owner),
		"binding",
		"run",
		"acquire",
		kubernetes.MinRunTTL,
	)
	if err == nil {
		t.Fatal("revoked environment admitted a new run")
	}
	removed, _ := templateFixture(t, map[string]TemplateRevision{newRev: newer}, newRev)
	if p, err := removed.usableRecipe(env); err != nil || p.Spec.Image != oldSpec.Image {
		t.Fatalf("pruned revision stopped serving its environment: %v", err)
	}
	_ = unstructured.SetNestedField(env.Object, true, "spec", revokedField)
	if _, err := removed.usableRecipe(env); err == nil {
		t.Fatal("removing a revoked revision from the catalog un-revoked its environment")
	}
}

func TestHistoricalDefinitionsDoNotConsumeSelectableSlots(t *testing.T) {
	base := testProfiles().current().byName["go"].Spec
	revisions := make(map[string]TemplateRevision)
	var current string
	for i := range 65 {
		spec := base
		spec.Image = fmt.Sprintf("example.invalid/workload@sha256:%064x", i+1)
		revision := fixtureRevision(t, spec)
		entry := TemplateRevision{Execution: spec, Deprecated: true}
		if i == 64 {
			entry.Deprecated = false
			current = revision
		}
		revisions[revision] = entry
	}
	profiles, _ := templateFixture(t, revisions, current)
	items := NewStore(
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		"ns",
		profiles,
	).CatalogTemplates()
	if len(profiles.current().revisions["go"]) != 65 || len(items) != 1 ||
		items[0].GetTemplate().GetRevision() != current {
		t.Fatal("historical revisions consumed public selectable catalog slots")
	}
}

func TestTemplateQuotaPolicyDoesNotChangeRecipe(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	entries := map[string]TemplateRevision{revision: {Execution: spec}}
	old, _ := templateFixture(t, entries, revision, 100)
	grown, _ := templateFixture(t, entries, revision, 1000)
	shrunk, _ := templateFixture(t, entries, revision, 1)
	digest := func(p *Profiles) string { return p.current().revisions["go"][revision].Digest }
	limit := func(p *Profiles) int { return p.current().capacityLimit["go"] }
	if digest(old) != digest(grown) || digest(grown) != digest(shrunk) ||
		limit(old) != 100 || limit(grown) != 1000 || limit(shrunk) != 1 {
		t.Fatal("quota changed immutable recipe or did not follow current policy")
	}
}

func TestExecutionTemplateDisplayDoesNotChangeRevision(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	p, path := templateFixture(t, map[string]TemplateRevision{revision: {Execution: spec, Display: TemplateDisplay{Name: "Display"}}}, revision)
	if p.current().capacityLimit["go"] != 100 {
		t.Fatal("capacity is not pooled by template ID")
	}
	display := NewStore(
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		"ns",
		p,
	).CatalogTemplates()[0]
	p2, _ := templateFixture(t, map[string]TemplateRevision{revision: {Execution: spec, Display: TemplateDisplay{Name: "Changed"}}}, revision)
	changed := NewStore(
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		"ns",
		p2,
	).CatalogTemplates()[0]
	if changed.DisplayToken == display.DisplayToken ||
		p2.current().revisions["go"][revision].Digest !=
			p.current().revisions["go"][revision].Digest {
		t.Fatal("display token and execution revision are coupled")
	}
	bad := strings.Replace(string(mustReadTemplate(t, path)), "templates:", "profiles:", 1)
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTemplates(path); err == nil {
		t.Fatal("legacy config silently accepted")
	}
	if err := validateTemplateDisplay(TemplateDisplay{Extensions: map[string]map[string]string{"example.com/catalog": {"category": "docs"}}}); err == nil {
		t.Fatal("unversioned metadata accepted")
	}
	if err := validateTemplateDisplay(TemplateDisplay{Extensions: map[string]map[string]string{"namespace": {"schema_version": "1"}}}); err == nil {
		t.Fatal("unqualified metadata accepted")
	}
}

func TestExecutionTemplateRetainedOnlyLastRevisionReload(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	initial, path := templateFixture(t, map[string]TemplateRevision{revision: {Execution: spec}}, revision)
	owner := kubernetes.Owner{Issuer: "issuer", Subject: "subject"}
	dyn := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	allocation, err := NewStore(dyn, "ns", initial).EnsurePendingOwnedRevision(
		t.Context(),
		"client",
		ownerHash(owner),
		owner,
		"binding",
		"go",
		revision,
		"fp",
		"op",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	for _, policy := range []TemplateRevision{{Execution: spec, Deprecated: true}, {Execution: spec, Revoked: true}} {
		encoded, err := yaml.Marshal(TemplatesFile{Templates: map[string]TemplateDefinition{"go": {MaxEnvironments: 100, Revisions: map[string]TemplateRevision{revision: policy}}}})
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, encoded, 0o600); err != nil {
			t.Fatal(err)
		}
		reloaded, err := LoadTemplates(path)
		if err != nil {
			t.Fatal(err)
		}
		catalog := NewStore(dyn, "ns", reloaded).CatalogTemplates()
		if reloaded.DefaultRevision("go") != "" || len(reloaded.current().revisions["go"]) != 1 ||
			len(catalog) != 0 {
			t.Fatal("retained-only revision became selectable or disappeared")
		}
		env, err := dyn.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(t.Context(), allocation.Environment.ID, metav1.GetOptions{})
		if err != nil {
			t.Fatal(err)
		}
		_, recipeErr := reloaded.usableRecipe(env)
		if (recipeErr == nil) == policy.Revoked {
			t.Fatal("deprecated revision should remain reattachable, revoked revision must be fenced")
		}
	}
	if _, err := LoadTemplates(path); err != nil {
		t.Fatal(err)
	}
	_, invalidPath := templateFixture(t, map[string]TemplateRevision{revision: {Execution: spec}}, revision)
	body := mustReadTemplate(t, invalidPath)
	body = []byte(strings.Replace(string(body), "  default: "+revision+"\n", "", 1))
	if err := os.WriteFile(invalidPath, body, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTemplates(invalidPath); err == nil {
		t.Fatal("selectable revision with no default accepted")
	}
}

func TestExecutionTemplateMetadataAggregateBound(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	// 238-byte namespace plus separator and 14-byte schema_version key.
	namespace := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 38) + "/catalog"
	if len(namespace) != 238 {
		t.Fatalf("namespace length = %d", len(namespace))
	}
	display := TemplateDisplay{Extensions: map[string]map[string]string{namespace: {"schema_version": "1", "custom": "opaque"}}}
	p, _ := templateFixture(t, map[string]TemplateRevision{revision: {Execution: spec, Display: display}}, revision)
	items := NewStore(
		dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()),
		"ns",
		p,
	).CatalogTemplates()
	if len(items) != 1 || items[0].Extensions[namespace+"/custom"] != "opaque" {
		t.Fatal("valid metadata lost in private catalog")
	}
	fields := display.Extensions[namespace]
	fields[strings.Repeat("x", 30)] = "opaque"
	if err := validateTemplateDisplay(display); err == nil {
		t.Fatal("oversized flattened public metadata key accepted")
	}
}

func mustReadTemplate(t *testing.T, path string) []byte {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

const pinnedGoRevision = "v1-7bef3b9ba40dc209f726786d2387aad29ef9bb2524bfc485e0db8bcbb3198e83"

func TestWorkspaceRetentionPolicyLeavesRevisionUnchanged(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	if revision != pinnedGoRevision {
		t.Fatalf("canonical revision changed: %s", revision)
	}
	for _, tc := range []struct {
		declared, want WorkspaceRetention
	}{
		{"", WorkspaceDelete},
		{WorkspaceRetain, WorkspaceRetain},
		{WorkspaceDelete, WorkspaceDelete},
	} {
		entries := map[string]TemplateRevision{
			revision: {Execution: spec, WorkspaceRetention: tc.declared},
		}
		p, _ := templateFixture(t, entries, revision)
		if p.current().retention["go"][revision] != tc.want || p.DefaultRevision("go") != revision {
			t.Fatalf("declared %q: retention=%q revision=%s",
				tc.declared, p.current().retention["go"][revision], p.DefaultRevision("go"))
		}
	}
}

func TestWorkspaceRetentionRejectsUnknownValues(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	path := filepath.Join(t.TempDir(), "templates.yaml")
	for _, value := range []WorkspaceRetention{"delete", "RETAIN", "Orphan", "true"} {
		entry := TemplateRevision{Execution: spec, WorkspaceRetention: value}
		file := TemplatesFile{Templates: map[string]TemplateDefinition{"go": {
			Default:         revision,
			MaxEnvironments: 1,
			Revisions:       map[string]TemplateRevision{revision: entry},
		}}}
		body, err := yaml.Marshal(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
		_, err = LoadTemplates(path)
		if err == nil || !strings.Contains(err.Error(), "workspaceRetention") {
			t.Fatalf("workspaceRetention %s: err=%v", value, err)
		}
	}
}

func TestRetainsWorkspaceFailsSafe(t *testing.T) {
	spec := testProfiles().current().byName["go"].Spec
	revision := fixtureRevision(t, spec)
	load := func(r TemplateRevision) *Profiles {
		r.Execution = spec
		def := revision
		if r.Deprecated || r.Revoked {
			def = ""
		}
		p, _ := templateFixture(t, map[string]TemplateRevision{revision: r}, def)
		return p
	}
	env := lifecycleAdminEnvironment(3, []any{})
	deleting := load(TemplateRevision{WorkspaceRetention: WorkspaceDelete, Deprecated: true})
	retaining := load(TemplateRevision{WorkspaceRetention: WorkspaceRetain})
	revoked := load(TemplateRevision{WorkspaceRetention: WorkspaceDelete, Revoked: true})
	absent := load(TemplateRevision{})
	mismatched := env.DeepCopy()
	_ = unstructured.SetNestedField(mismatched.Object, "sha256:other", "spec", "templateDigest")
	missing := env.DeepCopy()
	_ = unstructured.SetNestedField(missing.Object, "other", "spec", "templateID")
	for name, tc := range map[string]struct {
		profiles *Profiles
		env      *unstructured.Unstructured
		want     bool
	}{
		"delete":           {deleting, env, false},
		"retain":           {retaining, env, true},
		"absent":           {absent, env, false},
		"revoked delete":   {revoked, env, true},
		"revoked absent":   {load(TemplateRevision{Revoked: true}), env, true},
		"digest mismatch":  {deleting, mismatched, true},
		"absent mismatch":  {absent, mismatched, true},
		"missing revision": {deleting, missing, true},
		"absent missing":   {absent, missing, true},
		"nil catalog":      {nil, env, true},
	} {
		if got := tc.profiles.retainsWorkspace(tc.env); got != tc.want {
			t.Fatalf("%s: retainsWorkspace=%v, want %v", name, got, tc.want)
		}
	}
}
