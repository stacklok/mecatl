package app

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
	agents "github.com/stacklok/mecatl/engine/adapter/agentfs"
	"github.com/stacklok/mecatl/engine/adapter/memstore"
	"github.com/stacklok/mecatl/engine/adapter/mockllm"
	"github.com/stacklok/mecatl/engine/adapter/permpolicy"
	"github.com/stacklok/mecatl/engine/agent"
	"github.com/stacklok/mecatl/engine/governance"
	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/prompt"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	"github.com/stacklok/mecatl/internal/adapter/hookexec"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/adapter/server"
)

type discoveryResult struct {
	Models     []discoveryModel          `json:"models"`
	Providers  []discoveryProviderResult `json:"providers"`
	Returned   int                       `json:"returned"`
	Available  int                       `json:"available"`
	Truncated  bool                      `json:"truncated"`
	NextCursor string                    `json:"next_cursor"`
}

type discoveryProviderResult struct {
	ProviderID string `json:"provider_id"`
	ModelCount int    `json:"model_count"`
}

type discoveryModel struct {
	ProviderID   string    `json:"provider_id"`
	ModelID      string    `json:"model_id"`
	DisplayName  string    `json:"display_name"`
	Description  string    `json:"description"`
	Image        bool      `json:"image"`
	Reasoning    bool      `json:"reasoning"`
	ContextLimit int64     `json:"context_limit"`
	EffortLevels *[]string `json:"effort_levels,omitempty"`
}

func executeDiscovery(t *testing.T, inventory server.ModelInventory, args string) (session.ToolResult, discoveryResult) {
	t.Helper()
	call := session.ToolCall{ID: "call-1", Name: agentModelDiscoveryToolName, Args: json.RawMessage(args)}
	result, err := newAgentModelDiscoveryTool(inventory, nil).Execute(context.Background(), call, tool.Environment{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var decoded discoveryResult
	if !result.IsError {
		if err := json.Unmarshal([]byte(result.Content), &decoded); err != nil {
			t.Fatalf("decode discovery result: %v\n%s", err, result.Content)
		}
	}
	return result, decoded
}

func fixtureModels() []*mecatlv1.ModelInfo {
	return []*mecatlv1.ModelInfo{
		{ProviderId: "beta", Id: "shared-model", DisplayName: "Shared B", Reasoning: true, ContextLimit: 200000, PromptCached: true},
		{ProviderId: "alpha", Id: "shared-model", DisplayName: "Shared A", Image: true, ContextLimit: 128000},
		{ProviderId: "beta", Id: "unique", DisplayName: "Unique", ContextLimit: 64000},
		nil,
		{ProviderId: "", Id: "invalid"},
		{ProviderId: "gamma", Id: ""},
	}
}

func copyDiscoveryModelInfo(model *mecatlv1.ModelInfo) mecatlv1.ModelInfo {
	return mecatlv1.ModelInfo{
		Id:                model.GetId(),
		ProviderId:        model.GetProviderId(),
		DisplayName:       model.GetDisplayName(),
		Image:             model.GetImage(),
		Reasoning:         model.GetReasoning(),
		ContextLimit:      model.GetContextLimit(),
		PromptCached:      model.GetPromptCached(),
		EffortLevels:      slices.Clone(model.GetEffortLevels()),
		EffortLevelsKnown: model.GetEffortLevelsKnown(),
	}
}

func requireSuccess(t *testing.T, result session.ToolResult) {
	t.Helper()
	if result.IsError {
		t.Fatalf("unexpected tool error: %s", result.Content)
	}
}

func mutateDiscoveryCursor(t *testing.T, cursor string, mutate func(*agentModelDiscoveryCursor)) string {
	t.Helper()
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatalf("decode generated cursor: %v", err)
	}
	var envelope agentModelDiscoveryCursor
	if err := json.Unmarshal(decoded, &envelope); err != nil {
		t.Fatalf("decode generated cursor envelope: %v", err)
	}
	mutate(&envelope)
	return encodeAgentModelDiscoveryCursor(envelope)
}

func TestInvariant_agent_model_discovery_Scenario1_SelectableProviderFacets(t *testing.T) {
	result, got := executeDiscovery(t, newTestModelInventory(fixtureModels()), `{}`)
	requireSuccess(t, result)
	want := []discoveryProviderResult{{ProviderID: "alpha", ModelCount: 1}, {ProviderID: "beta", ModelCount: 2}}
	if fmt.Sprint(got.Providers) != fmt.Sprint(want) {
		t.Fatalf("providers = %+v, want %+v", got.Providers, want)
	}
	if len(got.Models) != 3 || got.Models[0].ProviderID != "alpha" || got.Models[1].ProviderID != "beta" || got.Models[1].ModelID != "shared-model" {
		t.Fatalf("models are not canonical distinct handles: %+v", got.Models)
	}
}

func TestInvariant_agent_model_discovery_Scenario1_FacetsAreInitialAndSafe(t *testing.T) {
	inventory := newTestModelInventory(fixtureModels())
	for _, args := range []string{`{"provider_id":"beta"}`, `{"model_id":"shared-model"}`, `{"query":"shared"}`} {
		result, _ := executeDiscovery(t, inventory, args)
		requireSuccess(t, result)
		if strings.Contains(result.Content, `"providers"`) {
			t.Fatalf("filtered result disclosed provider facet: %s", result.Content)
		}
	}
	firstResult, first := executeDiscovery(t, inventory, `{"limit":1}`)
	requireSuccess(t, firstResult)
	continuedResult, _ := executeDiscovery(t, inventory, fmt.Sprintf(`{"cursor":%q}`, first.NextCursor))
	requireSuccess(t, continuedResult)
	if strings.Contains(continuedResult.Content, `"providers"`) {
		t.Fatalf("continuation repeated provider facet: %s", continuedResult.Content)
	}
	emptyResult, empty := executeDiscovery(t, newTestModelInventory(nil), `{}`)
	requireSuccess(t, emptyResult)
	if !strings.Contains(emptyResult.Content, `"providers":[]`) || len(empty.Providers) != 0 || len(empty.Models) != 0 {
		t.Fatalf("empty inventory result is dishonest: %s", emptyResult.Content)
	}
}

func TestInvariant_agent_model_discovery_Scenario1_SingleDiscoveryTool(t *testing.T) {
	ctx := context.Background()
	cfg := fullyLoadedCfg(t)
	provider := mockllm.New(mockllm.TextTurn("ok"))
	reg := regForTest(provider, providerOpenAI, cfg.Model)
	shared, assets, _, _, closeAll, err := buildCatalog(ctx, isolateConfig(t, cfg), reg, provider, hookexec.New(nil), agents.NewRegistry(nil), memstore.New(), nil)
	if err != nil {
		t.Fatalf("buildCatalog: %v", err)
	}
	defer closeAll()
	selector, closeSelector, _ := assembleCatalog(ctx, cfg, reg, memstore.New(), hookexec.New(nil), &assets, catalogSession{provider: provider, providerID: providerOpenAI, model: cfg.Model})
	defer func() { _ = closeSelector() }()
	noFS, closeNoFS, _ := assembleCatalog(ctx, cfg, reg, memstore.New(), hookexec.New(nil), &assets, catalogSession{provider: provider, providerID: providerOpenAI, model: cfg.Model, noFS: true})
	defer func() { _ = closeNoFS() }()
	for name, catalog := range map[string]*tool.Catalog{"shared": shared, "selector": selector, "no-fs": noFS} {
		if _, ok := catalog.Lookup(agentModelDiscoveryToolName); !ok {
			t.Errorf("%s catalog missing %s", name, agentModelDiscoveryToolName)
		}
		for _, forbidden := range []string{"ListProviders", "DiscoverModelsV2"} {
			if _, ok := catalog.Lookup(forbidden); ok {
				t.Errorf("%s catalog registered forbidden compatibility tool %s", name, forbidden)
			}
		}
	}
}

func TestInvariant_agent_model_discovery_Scenario2_LiteralTermSearch(t *testing.T) {
	models := []*mecatlv1.ModelInfo{
		{ProviderId: "ÄLPHA", Id: "Vision-One", DisplayName: "Fast Reasoner"},
		{ProviderId: "unicode", Id: "é", DisplayName: "composed"},
		{ProviderId: "unicode", Id: "e\u0301", DisplayName: "decomposed"},
	}
	inventory := newTestModelInventory(models)
	result, got := executeDiscovery(t, inventory, `{"query":"  vision\u2003REASON  "}`)
	requireSuccess(t, result)
	if len(got.Models) != 1 || got.Models[0].ModelID != "Vision-One" {
		t.Fatalf("literal AND search across fields = %+v", got.Models)
	}
	_, composed := executeDiscovery(t, inventory, `{"query":"é"}`)
	_, decomposed := executeDiscovery(t, inventory, `{"query":"é"}`)
	if len(composed.Models) != 1 || composed.Models[0].ModelID != "é" || len(decomposed.Models) != 1 || decomposed.Models[0].ModelID != "é" {
		t.Fatalf("query unexpectedly normalized Unicode: composed=%+v decomposed=%+v", composed.Models, decomposed.Models)
	}
}

func TestInvariant_agent_model_discovery_Scenario2_NoQueryLanguage(t *testing.T) {
	models := []*mecatlv1.ModelInfo{
		{ProviderId: "literal", Id: "a.*", DisplayName: "regex"},
		{ProviderId: "literal", Id: "field:value", DisplayName: "field"},
		{ProviderId: "literal", Id: "-fast", DisplayName: "negation"},
		{ProviderId: "literal", Id: "x>10", DisplayName: "comparison"},
		{ProviderId: "literal", Id: `"quoted"`, DisplayName: "quotes"},
	}
	inventory := newTestModelInventory(models)
	for _, term := range []string{"a.*", "field:value", "-fast", "x>10", `"quoted"`} {
		result, got := executeDiscovery(t, inventory, fmt.Sprintf(`{"query":%q}`, term))
		requireSuccess(t, result)
		if len(got.Models) != 1 || got.Models[0].ModelID != term {
			t.Errorf("query %q was interpreted instead of matched literally: %+v", term, got.Models)
		}
	}
	_, noRegex := executeDiscovery(t, inventory, `{"query":".*"}`)
	if len(noRegex.Models) != 1 || noRegex.Models[0].ModelID != "a.*" {
		t.Fatalf("regex-looking term was treated as wildcard: %+v", noRegex.Models)
	}
}

func TestInvariant_agent_model_discovery_Scenario2_QueryValidationAndNonDisclosure(t *testing.T) {
	inventory := newTestModelInventory(fixtureModels())
	for _, omitted := range []string{`{"query":""}`, `{"query":" \u2003 "}`} {
		result, got := executeDiscovery(t, inventory, omitted)
		requireSuccess(t, result)
		if len(got.Models) != 3 || len(got.Providers) != 2 {
			t.Errorf("omitted query %s changed scope: %+v", omitted, got)
		}
	}
	invalidUTF8 := "{\"query\":\"secret" + string([]byte{0xff}) + "\"}"
	cases := []string{
		`{"query":"secret\tterm"}`,
		`{"query":"secret\nterm"}`,
		`{"query":"secret\u0085term"}`,
		fmt.Sprintf(`{"query":%q}`, strings.Repeat("s", 513)),
		`{"query":"one two three four five six seven eight nine"}`,
		fmt.Sprintf(`{"query":%q}`, strings.Repeat("s", 65)),
		fmt.Sprintf(`{"query":%q}`, strings.Repeat("a ", 7)+strings.Repeat("b", 250)),
		invalidUTF8,
	}
	for _, args := range cases {
		result, _ := executeDiscovery(t, inventory, args)
		if !result.IsError || len(result.Content) > maxAgentModelDiscoveryErrorBytes || strings.Contains(result.Content, "secret") {
			t.Errorf("invalid query was not rejected with a bounded nondisclosing error: args=%q result=%+v", args, result)
		}
	}
}

func TestInvariant_agent_model_discovery_Scenario2_AllProviderAndExactProviderSearch(t *testing.T) {
	inventory := newTestModelInventory(fixtureModels())
	_, all := executeDiscovery(t, inventory, `{"query":"shared"}`)
	_, beta := executeDiscovery(t, inventory, `{"provider_id":"beta","query":"shared"}`)
	unknownResult, unknown := executeDiscovery(t, inventory, `{"provider_id":"missing","query":"shared"}`)
	requireSuccess(t, unknownResult)
	if len(all.Models) != 2 || len(beta.Models) != 1 || beta.Models[0].ProviderID != "beta" {
		t.Fatalf("all/exact provider search mismatch: all=%+v beta=%+v", all.Models, beta.Models)
	}
	if len(unknown.Models) != 0 || unknown.Available != 0 || strings.Contains(unknownResult.Content, `"providers"`) {
		t.Fatalf("unknown provider inferred or fell back: %s", unknownResult.Content)
	}
}

func TestInvariant_agent_model_discovery_Scenario2_ExactFilterValidation(t *testing.T) {
	inventory := newTestModelInventory(fixtureModels())
	for _, args := range []string{
		`{"provider_id":" beta"}`,
		`{"provider_id":"beta "}`,
		`{"model_id":"shared\u0085model"}`,
		fmt.Sprintf(`{"provider_id":%q}`, strings.Repeat("p", 513)),
		`{"Provider_Id":"beta"}`,
		`{"pRoViDeR_Id":"beta"}`,
		`{"provider_id":"alpha","provider_id":"beta"}`,
		`{"provider_id":"alpha","Provider_Id":"beta"}`,
		`{"provider_id":null}`,
	} {
		result, _ := executeDiscovery(t, inventory, args)
		if !result.IsError || len(result.Content) > maxAgentModelDiscoveryErrorBytes || strings.Contains(result.Content, "alpha") || strings.Contains(result.Content, "beta") {
			t.Errorf("invalid raw or exact filter accepted or disclosed: args=%q result=%+v", args, result)
		}
	}
	_, exact := executeDiscovery(t, inventory, `{"provider_id":"beta","model_id":"Shared-Model"}`)
	if len(exact.Models) != 0 {
		t.Fatalf("exact filter was normalized: %+v", exact.Models)
	}
	_, first := executeDiscovery(t, inventory, `{"limit":1}`)
	invalidRestoredFilter := mutateDiscoveryCursor(t, first.NextCursor, func(cursor *agentModelDiscoveryCursor) {
		cursor.ProviderID = " beta"
	})
	restored, _ := executeDiscovery(t, inventory, fmt.Sprintf(`{"cursor":%q}`, invalidRestoredFilter))
	if !restored.IsError {
		t.Fatal("cursor-restored exact filter bypassed the first-page validator")
	}
}

func TestInvariant_agent_model_discovery_Scenario3_CursorTraversal(t *testing.T) {
	models := make([]*mecatlv1.ModelInfo, 0, 7)
	for i := 6; i >= 0; i-- {
		models = append(models, &mecatlv1.ModelInfo{ProviderId: "p", Id: fmt.Sprintf("m-%d", i)})
	}
	inventory := newTestModelInventory(models)
	args := `{"limit":2}`
	var ids []string
	for page := 0; page < 10; page++ {
		result, got := executeDiscovery(t, inventory, args)
		requireSuccess(t, result)
		for _, model := range got.Models {
			ids = append(ids, model.ModelID)
		}
		if got.NextCursor == "" {
			if got.Truncated {
				t.Fatal("final page is truncated without a cursor")
			}
			break
		}
		if !got.Truncated {
			t.Fatal("cursor is present while truncated is false")
		}
		args = fmt.Sprintf(`{"cursor":%q}`, got.NextCursor)
	}
	if got, want := strings.Join(ids, ","), "m-0,m-1,m-2,m-3,m-4,m-5,m-6"; got != want {
		t.Fatalf("cursor traversal = %q, want %q", got, want)
	}
}

func TestInvariant_agent_model_discovery_Scenario3_InventoryBoundCursor(t *testing.T) {
	original := fixtureModels()[:3]
	inventory := newTestModelInventory(original)
	_, first := executeDiscovery(t, inventory, `{"limit":1}`)
	if first.NextCursor == "" {
		t.Fatal("first page did not return cursor")
	}
	inventory.publish([]*mecatlv1.ModelInfo{original[2], original[0], original[1]})
	sameResult, same := executeDiscovery(t, inventory, fmt.Sprintf(`{"cursor":%q}`, first.NextCursor))
	requireSuccess(t, sameResult)
	if len(same.Models) != 1 {
		t.Fatalf("reordered identical inventory invalidated cursor: %+v", same)
	}
	variants := map[string][]*mecatlv1.ModelInfo{
		"addition": append(append([]*mecatlv1.ModelInfo(nil), original...), &mecatlv1.ModelInfo{ProviderId: "zeta", Id: "added"}),
		"removal":  original[:2],
	}
	for _, field := range []string{"provider_id", "model_id", "display_name", "image", "reasoning", "context_limit", "effort_levels_known_empty", "effort_levels"} {
		changed := append([]*mecatlv1.ModelInfo(nil), original...)
		modelCopy := copyDiscoveryModelInfo(original[0])
		changed[0] = &modelCopy
		switch field {
		case "provider_id":
			changed[0].ProviderId = "changed-provider"
		case "model_id":
			changed[0].Id = "changed-model"
		case "display_name":
			changed[0].DisplayName = "changed-display"
		case "image":
			changed[0].Image = !changed[0].Image
		case "reasoning":
			changed[0].Reasoning = !changed[0].Reasoning
		case "context_limit":
			changed[0].ContextLimit++
		case "effort_levels_known_empty":
			changed[0].EffortLevelsKnown = true
			changed[0].EffortLevels = nil
		case "effort_levels":
			changed[0].EffortLevelsKnown = true
			changed[0].EffortLevels = []string{"low", "high"}
		}
		variants[field] = changed
	}
	for name, changed := range variants {
		inventory.publish(changed)
		stale, _ := executeDiscovery(t, inventory, fmt.Sprintf(`{"cursor":%q}`, first.NextCursor))
		if !stale.IsError || !strings.Contains(stale.Content, "restart without a cursor") || strings.Contains(stale.Content, first.NextCursor) {
			t.Errorf("%s did not produce fixed restart error: %+v", name, stale)
		}
	}

	// Changing effort_levels on an already-known model must also invalidate the cursor.
	knownBase := []*mecatlv1.ModelInfo{
		{ProviderId: "alpha", Id: "m1", DisplayName: "M1", EffortLevelsKnown: true, EffortLevels: []string{"low"}},
		{ProviderId: "beta", Id: "m2", DisplayName: "M2", EffortLevelsKnown: true, EffortLevels: []string{"low"}},
	}
	knownInv := newTestModelInventory(knownBase)
	_, knownFirst := executeDiscovery(t, knownInv, `{"limit":1}`)
	knownChanged := []*mecatlv1.ModelInfo{
		{ProviderId: "alpha", Id: "m1", DisplayName: "M1", EffortLevelsKnown: true, EffortLevels: []string{"low", "high"}},
		knownBase[1],
	}
	knownInv.publish(knownChanged)
	staleKnown, _ := executeDiscovery(t, knownInv, fmt.Sprintf(`{"cursor":%q}`, knownFirst.NextCursor))
	if !staleKnown.IsError || !strings.Contains(staleKnown.Content, "restart without a cursor") {
		t.Errorf("levels-only change on known model did not invalidate cursor: %+v", staleKnown)
	}
}

func TestInvariant_agent_model_discovery_Scenario3_CursorValidation(t *testing.T) {
	inventory := newTestModelInventory(fixtureModels())
	_, first := executeDiscovery(t, inventory, `{"provider_id":"beta","query":"beta","limit":1}`)
	cursor := first.NextCursor
	if cursor == "" {
		t.Fatal("fixture did not produce cursor")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		t.Fatalf("decode generated cursor: %v", err)
	}
	var envelope map[string]any
	if err := json.Unmarshal(decoded, &envelope); err != nil {
		t.Fatalf("decode generated envelope: %v", err)
	}
	envelope["unknown"] = true
	unknownJSON, _ := json.Marshal(envelope)
	unknown := base64.RawURLEncoding.EncodeToString(unknownJSON)
	invalidCursors := []string{
		cursor + "=",
		unknown,
		strings.Repeat("a", 4097),
		"%%%",
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Version++ }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Terms = []string{"UPPER"} }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Terms = []string{"two terms"} }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Terms = make([]string, 9) }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Terms = []string{strings.Repeat("x", 65)} }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) {
			value.Terms = []string{strings.Repeat("a", 60), strings.Repeat("b", 60), strings.Repeat("c", 60), strings.Repeat("d", 60), strings.Repeat("e", 20)}
		}),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Limit = 0 }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Limit = 51 }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Offset = 0 }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Offset = 100 }),
		mutateDiscoveryCursor(t, cursor, func(value *agentModelDiscoveryCursor) { value.Digest = "BAD" }),
	}
	invalidArgs := []string{
		fmt.Sprintf(`{"cursor":%q,"provider_id":"beta"}`, cursor),
		fmt.Sprintf(`{"cursor":%q,"query":"shared"}`, cursor),
		fmt.Sprintf(`{"cursor":%q,"limit":1}`, cursor),
	}
	for _, invalidCursor := range invalidCursors {
		invalidArgs = append(invalidArgs, fmt.Sprintf(`{"cursor":%q}`, invalidCursor))
	}
	for _, invalidCursor := range invalidCursors {
		args := fmt.Sprintf(`{"cursor":%q}`, invalidCursor)
		result, _ := executeDiscovery(t, inventory, args)
		if !result.IsError || len(result.Content) > maxAgentModelDiscoveryErrorBytes || strings.Contains(result.Content, invalidCursor) {
			t.Errorf("invalid cursor accepted or disclosed: args length=%d result=%+v", len(args), result)
		}
	}
	for _, args := range invalidArgs[:3] {
		result, _ := executeDiscovery(t, inventory, args)
		if !result.IsError || len(result.Content) > maxAgentModelDiscoveryErrorBytes || strings.Contains(result.Content, cursor) {
			t.Errorf("invalid cursor arguments accepted or disclosed: args length=%d result=%+v", len(args), result)
		}
	}
	oversizedFilter := strings.Repeat("<", maxAgentModelDiscoveryFilterBytes)
	oversizedInventory := newTestModelInventory([]*mecatlv1.ModelInfo{{ProviderId: oversizedFilter, Id: "one"}, {ProviderId: oversizedFilter, Id: "two"}})
	unrepresentableCursor, _ := executeDiscovery(t, oversizedInventory, fmt.Sprintf(`{"provider_id":%q,"limit":1}`, oversizedFilter))
	if !unrepresentableCursor.IsError || unrepresentableCursor.Content != agentModelDiscoveryOutputError {
		t.Fatalf("overlong emitted cursor was usable instead of rejected: %+v", unrepresentableCursor)
	}
	result, got := executeDiscovery(t, inventory, fmt.Sprintf(`{"cursor":%q}`, cursor))
	requireSuccess(t, result)
	if len(got.Models) != 1 || got.Models[0].ProviderID != "beta" {
		t.Fatalf("cursor did not restore complete scope: %+v", got)
	}
}

func TestInvariant_agent_model_discovery_Scenario3_ByteBoundMakesProgress(t *testing.T) {
	models := make([]*mecatlv1.ModelInfo, 0, 50)
	for i := range 50 {
		models = append(models, &mecatlv1.ModelInfo{ProviderId: "p", Id: fmt.Sprintf("m-%02d", i), DisplayName: strings.Repeat("x", 1200)})
	}
	inventory := newTestModelInventory(models)
	result, first := executeDiscovery(t, inventory, `{"limit":50}`)
	requireSuccess(t, result)
	if len(result.Content) > maxAgentModelDiscoveryOutputBytes || first.Returned == 0 || first.Returned >= 50 || first.NextCursor == "" || !first.Truncated {
		t.Fatalf("byte-bounded first page made no progress or lied: bytes=%d result=%+v", len(result.Content), first)
	}
	continuedResult, continued := executeDiscovery(t, inventory, fmt.Sprintf(`{"cursor":%q}`, first.NextCursor))
	requireSuccess(t, continuedResult)
	if continued.Returned == 0 || continued.Models[0].ModelID != fmt.Sprintf("m-%02d", first.Returned) || strings.Contains(continuedResult.Content, `"providers"`) {
		t.Fatalf("continuation skipped first unreturned row or repeated facet: %+v", continued)
	}
	facetModels := make([]*mecatlv1.ModelInfo, 0, 1000)
	for i := range 1000 {
		facetModels = append(facetModels, &mecatlv1.ModelInfo{ProviderId: fmt.Sprintf("p%04d", i), Id: "same"})
	}
	facetInventory := newTestModelInventory(facetModels)
	facetOnly, _ := executeDiscovery(t, facetInventory, `{"limit":1}`)
	if !facetOnly.IsError || facetOnly.Content != agentModelDiscoveryOutputError {
		t.Fatalf("unrepresentable provider facet did not return bounded error: %+v", facetOnly)
	}
	filteredFacet, filtered := executeDiscovery(t, facetInventory, `{"query":"same","limit":1}`)
	requireSuccess(t, filteredFacet)
	if filtered.NextCursor == "" || strings.Contains(filteredFacet.Content, `"providers"`) {
		t.Fatalf("filtered page did not remain usable without facets: %+v", filtered)
	}
	continuedFacet, _ := executeDiscovery(t, facetInventory, fmt.Sprintf(`{"cursor":%q}`, filtered.NextCursor))
	if continuedFacet.IsError || strings.Contains(continuedFacet.Content, `"providers"`) {
		t.Fatalf("cursor page did not remain usable without facets: %+v", continuedFacet)
	}
	unrepresentable := newTestModelInventory([]*mecatlv1.ModelInfo{{ProviderId: strings.Repeat("p", maxAgentModelDiscoveryOutputBytes), Id: "m"}})
	tooLarge, _ := executeDiscovery(t, unrepresentable, `{}`)
	if !tooLarge.IsError || len(tooLarge.Content) > maxAgentModelDiscoveryErrorBytes {
		t.Fatalf("unrepresentable page did not return bounded error: %+v", tooLarge)
	}
}

func TestInvariant_agent_model_discovery_Scenario4_SystemPromptContainsWorkflowNotInventory(t *testing.T) {
	const model = "gpt-5"
	const inventoryMarker = "private-live-model-marker"
	const inventoryCount = 10007
	liveInventory := make([]*mecatlv1.ModelInfo, 0, inventoryCount)
	for i := range inventoryCount {
		liveInventory = append(liveInventory, &mecatlv1.ModelInfo{ProviderId: "live-provider-marker", Id: fmt.Sprintf("%s-%d", inventoryMarker, i)})
	}
	var captured prompt.Layered
	provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) { captured = req.System })}, mockllm.TextTurn("ok"))
	reg := regForTest(provider, providerOpenAI, model)
	assets := catalogAssets{modelInventory: newTestModelInventory(liveInventory)}
	factory := sessionEngineFactory(Config{Model: model}, reg, provider, memstore.New(), permpolicy.NewPolicy(defaultRules(), nil), hookexec.New(nil), nil, prompt.RootAssembler{}, assets, nil)
	built, err := factory(context.Background(), server.ProviderSelector{}, nil, server.ProfileDefault, "", session.ModeDefault)
	if err != nil {
		t.Fatalf("factory: %v", err)
	}
	defer func() { _ = built.Close() }()
	sess := session.New("discovery-prompt", session.ModeDefault, session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 1}, time.Now())
	run := built.Engine.Run(context.Background(), sess, memEnvironment("/ws"), agent.RunRequest{Text: "find a model"})
	for range run.Events() {
	}
	for _, clause := range []string{"DiscoverModels", "Omit delegation provider and model selectors by default", "before making a justified explicit choice", "model-router rows are delegation categories", "cannot switch the current session"} {
		if !strings.Contains(captured.StablePrefix, clause) {
			t.Errorf("StablePrefix missing workflow clause %q", clause)
		}
	}
	for _, forbidden := range []string{inventoryMarker, "live-provider-marker", strconv.Itoa(len(liveInventory))} {
		if strings.Contains(captured.StablePrefix, forbidden) {
			t.Errorf("StablePrefix embedded live inventory value %q", forbidden)
		}
	}
}

func TestInvariant_agent_model_discovery_Scenario4_ToolSpecificationContract(t *testing.T) {
	spec := newAgentModelDiscoveryTool(newTestModelInventory(nil), nil).Spec()
	for _, clause := range []string{"strings.Fields", "strings.ToLower", "all selectable providers", "exact", "cursor", "restart without a cursor", "providers", "32 KiB", "never probes", "never selects"} {
		if !strings.Contains(spec.Description, clause) {
			t.Errorf("tool description missing actionable contract clause %q: %s", clause, spec.Description)
		}
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(spec.Schema, &schema); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	for _, field := range []string{"provider_id", "model_id", "query", "cursor", "limit"} {
		if _, ok := schema.Properties[field]; !ok {
			t.Errorf("replacement schema missing %s", field)
		}
	}
	if len(schema.Properties) != 5 {
		t.Fatalf("replacement schema has unexpected properties: %v", schema.Properties)
	}
}

func TestInvariant_agent_model_discovery_Scenario4_SharedLiveInventory(t *testing.T) {
	published := &mecatlv1.ModelInfo{ProviderId: "p", Id: "m", DisplayName: "original", Image: true, Reasoning: true, ContextLimit: 42, PromptCached: true}
	inventory := newTestModelInventory([]*mecatlv1.ModelInfo{published})
	published.ProviderId, published.Id, published.DisplayName, published.Image, published.Reasoning, published.ContextLimit, published.PromptCached = "mutated", "mutated", "mutated", false, false, 0, false
	first := inventory.CurrentModelSnapshot().Models
	if len(first) != 1 || first[0].ProviderId != "p" || first[0].Id != "m" || first[0].DisplayName != "original" || !first[0].Image || !first[0].Reasoning || first[0].ContextLimit != 42 || !first[0].PromptCached {
		t.Fatalf("publisher mutation changed inventory: %+v", first)
	}
	first[0].ProviderId, first[0].DisplayName = "reader-mutated", "reader-mutated"
	second := inventory.CurrentModelSnapshot().Models
	if second[0].ProviderId != "p" || second[0].DisplayName != "original" {
		t.Fatalf("reader mutation changed inventory: %+v", second)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 100 {
				rows := inventory.CurrentModelSnapshot().Models
				rows[0].DisplayName = "concurrent-reader-mutation"
				result, got := executeDiscovery(t, inventory, `{}`)
				if result.IsError || len(got.Models) != 1 || got.Models[0].DisplayName != "original" {
					t.Errorf("discovery observed mutable inventory: result=%+v got=%+v", result, got)
					return
				}
			}
		}()
	}
	wg.Wait()
}

func TestADR_0369_Scenario2_RouterDiscovery(t *testing.T) {
	categories := []permconfig.RouterCategory{
		{Name: "fast", Description: "Quick mechanical work", Model: "private-target-a"},
		{Name: "deep", Description: "Careful architecture", Model: "private-target-b"},
	}
	inventory := newTestModelInventory([]*mecatlv1.ModelInfo{{ProviderId: "openai", Id: "gpt-5", DisplayName: "GPT-5"}})
	result, err := newAgentModelDiscoveryTool(inventory, categories).Execute(context.Background(), session.ToolCall{ID: "router", Args: json.RawMessage(`{}`)}, tool.Environment{})
	if err != nil || result.IsError {
		t.Fatalf("DiscoverModels: err=%v result=%+v", err, result)
	}
	var got discoveryResult
	if err := json.Unmarshal([]byte(result.Content), &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	want := []discoveryModel{
		{ProviderID: "model-router", ModelID: "deep", Description: "Careful architecture"},
		{ProviderID: "model-router", ModelID: "fast", Description: "Quick mechanical work"},
		{ProviderID: "openai", ModelID: "gpt-5", DisplayName: "GPT-5"},
	}
	if !reflect.DeepEqual(got.Models, want) {
		t.Fatalf("models = %+v, want %+v", got.Models, want)
	}
	if fmt.Sprint(got.Providers) != fmt.Sprint([]discoveryProviderResult{{ProviderID: "model-router", ModelCount: 2}, {ProviderID: "openai", ModelCount: 1}}) {
		t.Fatalf("providers = %+v", got.Providers)
	}
	if !modelDiscoveryAvailable(nil, nil, categories) {
		t.Fatal("router-only taxonomy did not make discovery available")
	}
	for name, candidate := range map[string][]permconfig.RouterCategory{
		"empty":    nil,
		"disabled": routerDiscoveryCategories(Config{RouterDisabled: true, RouterCategories: categories}),
	} {
		t.Run(name, func(t *testing.T) {
			result, err := newAgentModelDiscoveryTool(newTestModelInventory(nil), candidate).Execute(context.Background(), session.ToolCall{ID: session.ToolCallID(name), Args: json.RawMessage(`{}`)}, tool.Environment{})
			if err != nil || result.IsError {
				t.Fatalf("DiscoverModels: err=%v result=%+v", err, result)
			}
			var empty discoveryResult
			if err := json.Unmarshal([]byte(result.Content), &empty); err != nil {
				t.Fatalf("decode: %v", err)
			}
			if len(empty.Models) != 0 || modelDiscoveryAvailable(nil, nil, candidate) {
				t.Fatalf("%s taxonomy published or advertised router rows: %+v", name, empty.Models)
			}
		})
	}
	cfg := Config{ProviderDefinitions: permconfig.ProviderDefinitions{"model-router": {
		ID: "model-router", BaseURL: "https://provider.invalid/v1", DefaultModel: "hidden", APIFlavor: "openai-responses", Auth: permconfig.ProviderAuth{Method: "none"},
	}}}
	if _, err := buildProviderRegistry(cfg, fakeEnv(nil)); err == nil {
		t.Fatal("reserved model-router custom provider was admitted")
	}
}

func TestADR_0369_Scenario2_DiscoveryBounds(t *testing.T) {
	categories := []permconfig.RouterCategory{
		{Name: "zeta", Description: "first description", Model: "secret-z"},
		{Name: "alpha", Description: "second description", Model: "secret-a"},
	}
	ordered := discoveryProjection(nil, []permconfig.RouterCategory{
		{Name: "same", Description: "z-last", Model: "hidden-z"},
		{Name: "same", Description: "a-first", Model: "hidden-a"},
	})
	if len(ordered) != 2 || ordered[0].Description != "a-first" || ordered[1].Description != "z-last" {
		t.Fatalf("descriptions did not participate in canonical order: %+v", ordered)
	}
	lister := &fakeLister{models: []modelEntry{{ID: "must-not-fetch"}}}
	d := discoveryFixture(t, map[string]providerEntry{"direct": {lister: lister}})
	defer d.Close()
	d.view.Store(&discoverySnapshot{projection: server.ModelSnapshot{Models: []*mecatlv1.ModelInfo{{
		ProviderId: "direct", Id: "safe", DisplayName: "Safe direct", Image: true, Reasoning: true, ContextLimit: 123,
	}}}})
	discoveryTool := newAgentModelDiscoveryTool(d, categories)
	execute := func(args string) (session.ToolResult, discoveryResult) {
		result, err := discoveryTool.Execute(context.Background(), session.ToolCall{ID: "bounds", Args: json.RawMessage(args)}, tool.Environment{})
		if err != nil {
			t.Fatalf("Execute: %v", err)
		}
		var decoded discoveryResult
		if !result.IsError {
			if err := json.Unmarshal([]byte(result.Content), &decoded); err != nil {
				t.Fatalf("decode: %v", err)
			}
		}
		return result, decoded
	}
	_, targetSearch := execute(`{"query":"secret-a"}`)
	if len(targetSearch.Models) != 0 {
		t.Fatalf("category target entered discovery search: %+v", targetSearch.Models)
	}
	_, byDescription := execute(`{"query":"SECOND description"}`)
	if len(byDescription.Models) != 1 || byDescription.Models[0].ModelID != "alpha" {
		t.Fatalf("description search = %+v", byDescription.Models)
	}
	_, exact := execute(`{"provider_id":"model-router","model_id":"zeta"}`)
	if len(exact.Models) != 1 || exact.Models[0].Description != "first description" {
		t.Fatalf("exact router filter = %+v", exact.Models)
	}
	_, first := execute(`{"provider_id":"model-router","limit":1}`)
	if len(first.Models) != 1 || first.Models[0].ModelID != "alpha" || first.NextCursor == "" {
		t.Fatalf("canonical first page = %+v", first)
	}
	_, second := execute(fmt.Sprintf(`{"cursor":%q}`, first.NextCursor))
	if len(second.Models) != 1 || second.Models[0].ModelID != "zeta" {
		t.Fatalf("second page = %+v", second)
	}
	categories[1].Description = "changed description"
	stale, _ := execute(fmt.Sprintf(`{"cursor":%q}`, first.NextCursor))
	if !stale.IsError || stale.Content != agentModelDiscoveryStaleCursor {
		t.Fatalf("description change did not stale cursor: %+v", stale)
	}
	_, direct := execute(`{"provider_id":"direct"}`)
	if len(direct.Models) != 1 || direct.Models[0].DisplayName != "Safe direct" || !direct.Models[0].Image || !direct.Models[0].Reasoning || direct.Models[0].ContextLimit != 123 {
		t.Fatalf("direct metadata changed: %+v", direct.Models)
	}
	if lister.calls.Load() != 0 {
		t.Fatalf("discovery probed/refreshed provider %d time(s)", lister.calls.Load())
	}
	large := []permconfig.RouterCategory{{Name: "large", Description: strings.Repeat("x", 512), Model: "secret"}}
	largeResult, err := newAgentModelDiscoveryTool(newTestModelInventory(nil), large).Execute(context.Background(), session.ToolCall{ID: "large", Args: json.RawMessage(`{}`)}, tool.Environment{})
	if err != nil || largeResult.IsError || len(largeResult.Content) > maxAgentModelDiscoveryOutputBytes || strings.Contains(largeResult.Content, "secret") {
		t.Fatalf("bounded router result = err %v result %+v", err, largeResult)
	}
}

func TestADR_0369_Scenario2_RootSelectionUnaffected(t *testing.T) {
	provider := mockllm.New(mockllm.TextTurn("unused"))
	reg := regForTest(provider, providerOpenAI, "gpt-5")
	if _, err := resolveProviderSelection(reg, "model-router"); err == nil {
		t.Fatal("CreateSession provider resolution accepted model-router")
	}
	built, err := buildIsolated(t, context.Background(), Config{
		UseMock: true, Workspace: t.TempDir(), NoSoul: true,
		RouterCategories: []permconfig.RouterCategory{{Name: "router-only", Description: "delegated work", Model: "private-target"}},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	defer built.Close()
	for _, row := range built.Service.ListModels(context.Background()) {
		if row.GetProviderId() == providerModelRouter {
			t.Fatalf("ListModels published router row: %+v", row)
		}
	}
	harness := server.NewHarnessServer(built.Service)
	listed, err := harness.ListModels(context.Background(), &mecatlv1.ListModelsRequest{})
	if err != nil {
		t.Fatalf("/models backing ListModels: %v", err)
	}
	for _, row := range listed.GetModels() {
		if row.GetProviderId() == providerModelRouter {
			t.Fatalf("/models published router row: %+v", row)
		}
	}
	if _, err := harness.CreateSession(context.Background(), &mecatlv1.CreateSessionRequest{ProviderId: providerModelRouter, ModelId: "router-only"}); err == nil {
		t.Fatal("CreateSession accepted model-router")
	}
	cfg := Config{Model: "gpt-5", RouterCategories: []permconfig.RouterCategory{{Name: "router-only", Description: "delegated work", Model: "private-target"}}}
	assets := catalogAssets{modelInventory: newTestModelInventory(nil)}
	catalog, closeCatalog, _ := assembleCatalog(context.Background(), cfg, reg, memstore.New(), hookexec.New(nil), &assets, catalogSession{provider: provider, providerID: providerOpenAI, model: "gpt-5"})
	defer func() { _ = closeCatalog() }()
	if _, ok := catalog.Lookup(agentModelDiscoveryToolName); !ok {
		t.Fatal("router-only taxonomy did not advertise DiscoverModels")
	}
}
func TestInvariant_agent_model_discovery_Scenario4_PermissionPostureUnchanged(t *testing.T) {
	discovery := newAgentModelDiscoveryTool(newTestModelInventory(nil), nil)
	if !discovery.ReadOnly() {
		t.Fatal("DiscoverModels must remain read-only")
	}
	call := session.NewToolCall("id", agentModelDiscoveryToolName, json.RawMessage(`{}`))
	for name, rules := range map[string][]governance.Rule{"default": defaultRules(), "production": mainRules(Config{})} {
		decision := permpolicy.NewPolicy(rules, nil).Evaluate(context.Background(), "s1", session.ModeDefault, call, nil)
		if decision.Decision.Effect != governance.Ask {
			t.Errorf("%s permission posture = %v, want unchanged Ask", name, decision.Decision.Effect)
		}
	}
	for _, rule := range mainRules(Config{}) {
		if rule.Tool == agentModelDiscoveryToolName {
			t.Fatalf("DiscoverModels gained a special permission rule: %+v", rule)
		}
	}
}

func TestADR_0369_Scenario5_ModelVisibleWorkflow(t *testing.T) {
	ctx := context.Background()
	const model = "gpt-5"
	const poisonCategory = "poison-router-category"
	const poisonAlias = "poison-alias"

	capturePerSession := func(assets catalogAssets) prompt.Layered {
		t.Helper()
		var captured prompt.Layered
		provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
			captured = req.System
		})}, mockllm.TextTurn("ok"))
		factory := sessionEngineFactory(Config{Model: model}, regForTest(provider, providerOpenAI, model), provider,
			memstore.New(), permpolicy.NewPolicy(defaultRules(), nil), hookexec.New(nil), nil,
			prompt.RootAssembler{}, assets, nil)
		built, err := factory(ctx, server.ProviderSelector{}, nil, server.ProfileDefault, "", session.ModeDefault)
		if err != nil {
			t.Fatalf("sessionEngineFactory: %v", err)
		}
		t.Cleanup(func() { _ = built.Close() })
		sess := session.New("model-visible-workflow", session.ModeDefault,
			session.EnvironmentRef{Kind: session.EnvKindLocal, ID: "/ws", Revision: "in-tree-v1"}, session.Limits{MaxTurns: 1}, time.Now())
		for range built.Engine.Run(ctx, sess, memEnvironment("/ws"), agent.RunRequest{Text: "hi"}).Events() {
		}
		if captured.StablePrefix == "" {
			t.Fatal("per-session factory did not make an LLM request")
		}
		return captured
	}

	perSession := capturePerSession(catalogAssets{modelInventory: newTestModelInventory([]*mecatlv1.ModelInfo{{ProviderId: "direct-provider", Id: "direct-model"}})})
	for _, clause := range []string{
		"Omit delegation provider and model selectors by default",
		"DiscoverModels before making a justified explicit choice",
		"model-router rows are delegation categories rather than session-selection targets",
	} {
		if !strings.Contains(perSession.StablePrefix, clause) {
			t.Errorf("per-session StablePrefix missing delegation workflow clause %q", clause)
		}
	}
	for _, forbidden := range []string{poisonCategory, poisonAlias} {
		if strings.Contains(perSession.StablePrefix, forbidden) {
			t.Errorf("per-session StablePrefix embeds configured taxonomy value %q", forbidden)
		}
	}
	withoutDiscovery := capturePerSession(catalogAssets{})
	if strings.Contains(withoutDiscovery.StablePrefix, "Omit delegation provider and model selectors by default") {
		t.Fatal("per-session factory advertises delegation discovery without DiscoverModels")
	}

	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("HOME", "")
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}
	var shared prompt.Layered
	provider := mockllm.NewWith([]mockllm.Option{mockllm.WithRequestObserver(func(req port.LLMRequest) {
		shared = req.System
	})}, mockllm.TextTurn("ok"))
	built, err := Build(ctx, Config{
		Workspace: workspace, Model: "mock", StoreDir: t.TempDir(), NoSoul: true, NoUserModel: true,
		MockProvider:     provider,
		RouterCategories: []permconfig.RouterCategory{{Name: poisonCategory, Description: "poison description", Model: poisonAlias}},
	})
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	t.Cleanup(built.Close)
	sess, err := built.Service.CreateSession(ctx, session.ModeDefault, session.Limits{})
	if err != nil {
		t.Fatalf("CreateSession: %v", err)
	}
	run, err := built.Service.StartRunContent(ctx, sess.ID, "hi", nil)
	if err != nil {
		t.Fatalf("StartRunContent: %v", err)
	}
	for range run.Events() {
	}
	if !strings.Contains(shared.StablePrefix, "Omit delegation provider and model selectors by default") {
		t.Fatal("shared/default factory omitted the delegation workflow")
	}
	for _, forbidden := range []string{poisonCategory, poisonAlias} {
		if strings.Contains(shared.StablePrefix, forbidden) {
			t.Errorf("shared/default StablePrefix embeds configured taxonomy value %q", forbidden)
		}
	}
}

func TestADR_0369_Scenario5_ToolSpecification(t *testing.T) {
	const poisonCategory = "poison-router-category"
	const poisonAlias = "poison-alias"
	spec := newAgentModelDiscoveryTool(newTestModelInventory(nil), []permconfig.RouterCategory{{Name: poisonCategory, Description: "poison description", Model: poisonAlias}}).Spec()
	for _, clause := range []string{
		"model-router", "delegation categories", "description", "effort_levels", "literal search", "bounded", "never probes", "never selects", "never changes the current session",
	} {
		if !strings.Contains(spec.Description, clause) {
			t.Errorf("DiscoverModels specification missing contract clause %q: %s", clause, spec.Description)
		}
	}
	for _, forbidden := range []string{poisonCategory, poisonAlias} {
		if strings.Contains(spec.Description, forbidden) || strings.Contains(string(spec.Schema), forbidden) {
			t.Errorf("DiscoverModels static specification embeds configured taxonomy value %q", forbidden)
		}
	}
}

func TestDiscoverModelsExposesEffortLevelsAndOmitsOnRouterRows(t *testing.T) {
	inventory := newTestModelInventory([]*mecatlv1.ModelInfo{
		{ProviderId: "anthropic", Id: "claude-opus", DisplayName: "Opus", Reasoning: true, EffortLevels: []string{"low", "medium", "high", "xhigh", "max"}, EffortLevelsKnown: true},
		{ProviderId: "openai", Id: "gpt-plain", DisplayName: "Plain", Reasoning: false, EffortLevels: nil, EffortLevelsKnown: true},
		{ProviderId: "openrouter", Id: "mystery", DisplayName: "Mystery", Reasoning: true, EffortLevels: nil, EffortLevelsKnown: false},
	})
	categories := []permconfig.RouterCategory{
		{Name: "deep", Description: "Hard architecture work", Model: "opus-alias"},
	}
	call := session.ToolCall{ID: "call-effort", Name: agentModelDiscoveryToolName, Args: json.RawMessage(`{}`)}
	res, err := newAgentModelDiscoveryTool(inventory, categories).Execute(context.Background(), call, tool.Environment{})
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	requireSuccess(t, res)

	var raw struct {
		Models []map[string]any `json:"models"`
	}
	if err := json.Unmarshal([]byte(res.Content), &raw); err != nil {
		t.Fatalf("unmarshal raw: %v\n%s", err, res.Content)
	}
	byKey := map[string]map[string]any{}
	for _, m := range raw.Models {
		byKey[m["provider_id"].(string)+"/"+m["model_id"].(string)] = m
	}

	// 1. Known non-empty levels: effort_levels present, effort_levels_known omitted.
	opus := byKey["anthropic/claude-opus"]
	if _, present := opus["effort_levels_known"]; present {
		t.Fatalf("anthropic/claude-opus must omit effort_levels_known, got %#v", opus)
	}
	wantLevels := []any{"low", "medium", "high", "xhigh", "max"}
	if fmt.Sprint(opus["effort_levels"]) != fmt.Sprint(wantLevels) {
		t.Fatalf("anthropic/claude-opus effort_levels = %v, want %v", opus["effort_levels"], wantLevels)
	}

	// 2. Known empty levels: effort_levels=[] (present, empty array, not null).
	plain := byKey["openai/gpt-plain"]
	if _, present := plain["effort_levels_known"]; present {
		t.Fatalf("openai/gpt-plain must omit effort_levels_known, got %#v", plain)
	}
	plainLevels, ok := plain["effort_levels"].([]any)
	if !ok || len(plainLevels) != 0 {
		t.Fatalf("openai/gpt-plain effort_levels = %#v, want empty JSON array []", plain["effort_levels"])
	}

	// 3. Unknown levels: effort_levels omitted.
	mystery := byKey["openrouter/mystery"]
	if _, present := mystery["effort_levels_known"]; present {
		t.Fatalf("openrouter/mystery must omit effort_levels_known, got %#v", mystery)
	}
	if _, present := mystery["effort_levels"]; present {
		t.Fatalf("openrouter/mystery must omit effort_levels when unknown, got %#v", mystery["effort_levels"])
	}

	// 4. model-router category row: omits effort_levels and effort_levels_known.
	routerRow := byKey["model-router/deep"]
	if _, present := routerRow["effort_levels_known"]; present {
		t.Fatalf("model-router row must omit effort_levels_known, got %#v", routerRow)
	}
	if _, present := routerRow["effort_levels"]; present {
		t.Fatalf("model-router row must omit effort_levels, got %#v", routerRow)
	}

	// 5. query search does NOT match effort_levels tokens.
	queryCall := session.ToolCall{ID: "call-q", Name: agentModelDiscoveryToolName, Args: json.RawMessage(`{"query":"xhigh"}`)}
	qRes, err := newAgentModelDiscoveryTool(inventory, categories).Execute(context.Background(), queryCall, tool.Environment{})
	if err != nil {
		t.Fatalf("query Execute: %v", err)
	}
	requireSuccess(t, qRes)
	var qDecoded discoveryResult
	if err := json.Unmarshal([]byte(qRes.Content), &qDecoded); err != nil {
		t.Fatalf("decode query: %v", err)
	}
	if len(qDecoded.Models) != 0 {
		t.Fatalf("query 'xhigh' matched effort_levels instead of text fields: %+v", qDecoded.Models)
	}

	// 6. Deterministic sort tie-breaking on effort_levels (nil < [] < ["high"] < ["low","medium"]).
	tieModels := []*mecatlv1.ModelInfo{
		{ProviderId: "p", Id: "m", DisplayName: "M", EffortLevelsKnown: true, EffortLevels: []string{"low", "medium"}},
		{ProviderId: "p", Id: "m", DisplayName: "M", EffortLevelsKnown: false},
		{ProviderId: "p", Id: "m", DisplayName: "M", EffortLevelsKnown: true, EffortLevels: []string{"high"}},
		{ProviderId: "p", Id: "m", DisplayName: "M", EffortLevelsKnown: true, EffortLevels: nil},
	}
	projected := discoveryProjection(tieModels, nil)
	if len(projected) != 4 ||
		projected[0].EffortLevels != nil ||
		projected[1].EffortLevels == nil || len(*projected[1].EffortLevels) != 0 ||
		!slices.Equal(*projected[2].EffortLevels, []string{"high"}) ||
		!slices.Equal(*projected[3].EffortLevels, []string{"low", "medium"}) {
		t.Fatalf("effort sort tie-breaking not deterministic: %+v", projected)
	}
}
