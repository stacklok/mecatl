package provider

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

// setTestRecipe records s as env's recipe with its template identity and snapshot.
func setTestRecipe(env *unstructured.Unstructured, s ProfileSpec) {
	spec, _, _ := unstructured.NestedMap(env.Object, "spec")
	if spec == nil {
		spec = map[string]any{}
	}
	withTestRecipe(spec, s)
	_ = unstructured.SetNestedMap(env.Object, spec, "spec")
}

func withTestRecipe(spec map[string]any, s ProfileSpec) map[string]any {
	recipe, err := recipeObject(s)
	if err != nil {
		panic(err)
	}
	revision, err := CanonicalTemplateRevision(s)
	if err != nil {
		panic(err)
	}
	spec[recipeField] = recipe
	spec["templateRevision"], spec["templateDigest"] = revision, templateDigest(revision)
	spec["image"], spec["storageClass"] = s.Image, s.StorageClass
	spec["storageSize"] = s.StorageSize
	spec["resources"] = map[string]any{
		"cpuRequest":    s.CPURequest,
		"memoryRequest": s.MemoryRequest,
		"cpuLimit":      s.CPULimit,
		"memoryLimit":   s.MemoryLimit,
	}
	return spec
}

func TestRecipeRoundTripKeepsTheCanonicalRevision(t *testing.T) {
	base := testProfiles().byName["go"].Spec
	seconds := int64(30)
	variants := map[string]func(*ProfileSpec){
		"base":                   func(*ProfileSpec) {},
		"default capabilities":   func(s *ProfileSpec) { s.Capabilities = nil },
		"empty pull secrets":     func(s *ProfileSpec) { s.ImagePullSecrets = []string{} },
		"empty node selector":    func(s *ProfileSpec) { s.NodeSelector = map[string]string{} },
		"empty tolerations":      func(s *ProfileSpec) { s.Tolerations = []corev1.Toleration{} },
		"odd duration":           func(s *ProfileSpec) { s.MaxCommandDuration = oddDuration },
		"scheduling and secrets": func(s *ProfileSpec) { scheduled(s, &seconds) },
	}
	for name, mutate := range variants {
		t.Run(name, func(t *testing.T) {
			spec := base
			mutate(&spec)
			env := testEnvironment()
			setTestRecipe(env, spec)
			want, _ := CanonicalTemplateRevision(spec)
			got, err := environmentRecipe(env)
			if err != nil || got.Digest != templateDigest(want) {
				t.Fatalf("round trip = %v, %v", got.Digest, err)
			}
		})
	}
}

func scheduled(s *ProfileSpec, seconds *int64) {
	s.ImagePullSecrets = []string{"registry"}
	s.NodeSelector = map[string]string{"pool": "build"}
	s.Tolerations = []corev1.Toleration{{
		Key:               "drain",
		Operator:          corev1.TolerationOpExists,
		Effect:            corev1.TaintEffectNoExecute,
		TolerationSeconds: seconds,
	}}
}

func setSpec(value any, path ...string) func(*unstructured.Unstructured) {
	return func(env *unstructured.Unstructured) {
		_ = unstructured.SetNestedField(env.Object, value, append([]string{"spec"}, path...)...)
	}
}

func TestEnvironmentRecipeRejectsTampering(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(*unstructured.Unstructured)
		want   error
	}{
		"missing": {func(env *unstructured.Unstructured) {
			unstructured.RemoveNestedField(env.Object, "spec", recipeField)
		}, errRecipeMissing},
		"recipe field":   {setSpec("2Gi", recipeField, "storageSize"), errRecipeMismatch},
		"unknown field":  {setSpec("x", recipeField, "extra"), errRecipeMismatch},
		"invalid bounds": {setSpec(int64(0), recipeField, "maxFileBytes"), errRecipeMismatch},
		"digest":         {setSpec(zeroDigest, "templateDigest"), errRecipeMismatch},
		"snapshot image": {setSpec("other@"+zeroDigest, "image"), errRecipeMismatch},
		"not an object":  {setSpec("recipe", recipeField), errRecipeMismatch},
		"rejected": {func(env *unstructured.Unstructured) {
			spec := testProfiles().byName["go"].Spec
			spec.MaxFileBytes = 64 << 20
			setTestRecipe(env, spec)
		}, errRecipeRejected},
	} {
		t.Run(name, func(t *testing.T) {
			env := testEnvironment()
			tc.mutate(env)
			if _, err := environmentRecipe(env); !errors.Is(err, tc.want) {
				t.Fatalf("err = %v, want %v", err, tc.want)
			}
		})
	}
}

func reconcileTwice(t *testing.T, r *Reconciler, name string) {
	t.Helper()
	t.Cleanup(r.queue.ShutDown)
	for range 2 {
		if err := r.Reconcile(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
}

const oddDuration = 90*time.Second + 1

var (
	zeroRevision = "v1-" + strings.Repeat("0", 64)
	zeroDigest   = templateDigest(zeroRevision)
)

func getNamed(
	t *testing.T,
	d *dynamicfake.FakeDynamicClient,
	name string,
) *unstructured.Unstructured {
	t.Helper()
	res := d.Resource(ExecutionEnvironmentGVR).Namespace("ns")
	env, err := res.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return env
}

func TestPrunedRevisionKeepsServingFromTheRecipe(t *testing.T) {
	env := testEnvironment()
	profiles := testProfiles()
	profiles.revisions["go"] = map[string]resolvedProfile{}
	profiles.retention["go"] = map[string]WorkspaceRetention{}
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	reconcileTwice(t, NewReconciler(d, k, "ns", profiles), env.GetName())
	pod, err := k.CoreV1().Pods("ns").Get(t.Context(), "executor-test", metav1.GetOptions{})
	if err != nil || pod.Spec.Containers[0].Image != testProfiles().byName["go"].Spec.Image {
		t.Fatalf("pruned revision did not provision from its recipe: %v", err)
	}
	if !profiles.retainsWorkspace(env) || profiles.declaresWorkspaceDelete(env) {
		t.Fatal("a revision missing from the catalog must retain its workspace")
	}
}

func TestReconcileBackfillsTheRecipeFromHistory(t *testing.T) {
	base := testProfiles().byName["go"].Spec
	oversized := base
	oversized.MaxFileBytes = 64 << 20
	for name, tc := range map[string]struct {
		history *ProfileSpec
		env     func(*unstructured.Unstructured)
		want    error
		pods    int
	}{
		"history":    {history: &base, pods: 1},
		"no history": {want: errRecipeMissing},
		"forged digest": {
			history: &base,
			want:    errRecipeMissing,
			env:     setSpec(zeroDigest, "templateDigest"),
		},
		"snapshot mismatch": {
			history: &base,
			want:    errRecipeMissing,
			env:     setSpec("other@"+zeroDigest, "image"),
		},
		"rejected by this release": {history: &oversized, want: errRecipeRejected},
	} {
		t.Run(name, func(t *testing.T) {
			env := testEnvironment()
			profiles := testProfiles()
			if tc.history != nil {
				setTestRecipe(env, *tc.history)
				if err := profiles.LoadHistory(historyFile(t, *tc.history)); err != nil {
					t.Fatal(err)
				}
			}
			unstructured.RemoveNestedField(env.Object, "spec", recipeField)
			if tc.env != nil {
				tc.env(env)
			}
			d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
			k := kubefake.NewSimpleClientset()
			reconcileTwice(t, NewReconciler(d, k, "ns", profiles), env.GetName())
			got := getNamed(t, d, env.GetName())
			_, recipeErr := environmentRecipe(got)
			pods, _ := k.CoreV1().Pods("ns").List(t.Context(), metav1.ListOptions{})
			if !errors.Is(recipeErr, tc.want) || len(pods.Items) != tc.pods ||
				textNested(got.Object, statusField, "fenceState") != fenceHealthy {
				t.Fatalf("recipe = %v, pods = %d, status = %v",
					recipeErr, len(pods.Items), got.Object["status"])
			}
		})
	}
}

func TestReconcileRefusesARecipeThisReleaseRejectsWithoutFencing(t *testing.T) {
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	spec := testProfiles().byName["go"].Spec
	spec.MaxFileBytes = 64 << 20
	setTestRecipe(env, spec)
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	profiles := testProfiles()
	reconcileTwice(t, NewReconciler(d, k, "ns", profiles), env.GetName())
	got := getNamed(t, d, env.GetName())
	if textNested(got.Object, statusField, "fenceState") != fenceHealthy ||
		readyReason(got) != "RecipeRejected" || conditionTrue(got, "Ready") ||
		len(k.Actions()) != 0 {
		t.Fatalf("rejected recipe status = %v, actions = %v", got.Object["status"], k.Actions())
	}
	var kerr *kubernetes.Error
	if _, err := profiles.usableRecipe(got); !errors.As(err, &kerr) ||
		kerr.Code != kubernetes.CodeNotReady || kerr.Retryable {
		t.Fatalf("usableRecipe = %v", err)
	}
}

func historyFile(t *testing.T, s ProfileSpec) string {
	t.Helper()
	revision, err := CanonicalTemplateRevision(s)
	if err != nil {
		t.Fatal(err)
	}
	execution := map[string]any{
		"image": s.Image, "storageClass": s.StorageClass, "storageSize": s.StorageSize,
		"cpuRequest": s.CPURequest, "memoryRequest": s.MemoryRequest,
		"cpuLimit": s.CPULimit, "memoryLimit": s.MemoryLimit,
		"ephemeralStorageRequest": s.EphemeralStorageRequest,
		"ephemeralStorageLimit":   s.EphemeralStorageLimit,
		"tmpSizeLimit":            s.TmpSizeLimit, "runtimeClassName": s.RuntimeClassName,
		"maxFileBytes": s.MaxFileBytes, "maxCommandBytes": s.MaxCommandBytes,
		"maxCommandDuration": "1m", "capabilities": s.Capabilities,
	}
	body, err := json.Marshal(map[string]any{
		"definitions":   map[string]any{"go": map[string]any{revision: execution}},
		"networkPolicy": map[string]any{"workloadProfiles": map[string]any{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "lifetime.json")
	if err := os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestLoadHistoryRejectsANonCanonicalRevision(t *testing.T) {
	spec := testProfiles().byName["go"].Spec
	path := historyFile(t, spec)
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	revision, _ := CanonicalTemplateRevision(spec)
	tampered := strings.Replace(string(body), revision, zeroRevision, 1)
	if err := os.WriteFile(path, []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := testProfiles().LoadHistory(path); err == nil {
		t.Fatal("history entry not matching its revision was accepted")
	}
}

func TestRevocationIsStickyOnTheEnvironment(t *testing.T) {
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	revoking := testProfiles()
	revoking.eligibility["go"][revoking.defaultRevision["go"]] = TemplatePolicy{Revoked: true}
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	reconcileTwice(t, NewReconciler(d, k, "ns", revoking), env.GetName())
	got := getNamed(t, d, env.GetName())
	if !specRevoked(got) {
		t.Fatal("catalog revocation not recorded on the environment")
	}
	for name, profiles := range map[string]*Profiles{
		"unrevoked": testProfiles(),
		"pruned":    {revisions: map[string]map[string]resolvedProfile{}},
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := profiles.usableRecipe(got); !codeIs(err, kubernetes.CodeNotReady) {
				t.Fatalf("revocation was undone: %v", err)
			}
			reconcileTwice(t, NewReconciler(d, k, "ns", profiles), env.GetName())
			pods, _ := k.CoreV1().Pods("ns").List(t.Context(), metav1.ListOptions{})
			if len(pods.Items) != 0 || !specRevoked(getNamed(t, d, env.GetName())) {
				t.Fatal("revoked environment was provisioned or un-revoked")
			}
		})
	}
}

func TestReconcileFencesARecipeDigestMismatch(t *testing.T) {
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	_ = unstructured.SetNestedField(env.Object, "2Gi", "spec", recipeField, "storageSize")
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	reconcileTwice(t, NewReconciler(d, k, "ns", testProfiles()), env.GetName())
	if textNested(getNamed(t, d, env.GetName()).Object, statusField, "fenceState") != fenceUnknown {
		t.Fatal("mismatched recipe was not fenced")
	}
	if len(k.Actions()) != 0 {
		t.Fatalf("mismatched recipe touched runtime resources: %v", k.Actions())
	}
}

func TestInFlightReplacementHoldsARejectedRecipeAndFencesAMismatch(t *testing.T) {
	rejected := testProfiles().byName["go"].Spec
	rejected.MaxFileBytes = 64 << 20
	for _, phase := range []string{"Quiescing", "CreatingReplacement"} {
		for name, tc := range map[string]struct {
			mutate func(*unstructured.Unstructured)
			fence  string
			reason string
		}{
			"rejected": {
				func(e *unstructured.Unstructured) { setTestRecipe(e, rejected) },
				fenceHealthy, "RecipeRejected",
			},
			"mismatch": {setSpec("2Gi", recipeField, "storageSize"), fenceUnknown, "FenceUnknown"},
		} {
			t.Run(phase+"/"+name, func(t *testing.T) {
				env := lifecycleAdminEnvironment(3, []any{})
				q := adminRequestFixture()
				if phase == "CreatingReplacement" {
					proof := terminationProof(q, terminalExecutor())
					_ = unstructured.SetNestedMap(env.Object, proof, "status", "terminationProof")
					unstructured.RemoveNestedField(env.Object, "status", "pod")
				}
				op := map[string]any{
					"id": q.OperationID, "type": replaceExecutor, "phase": phase,
					"expectedEpoch":  int64(q.ExpectedEpoch),
					"expectedPodUID": q.ExpectedPodUID, "expectedPVCUID": q.ExpectedPVCUID,
				}
				_ = unstructured.SetNestedMap(env.Object, op, "status", "lifecycleOperation")
				tc.mutate(env)
				d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
				k := kubefake.NewSimpleClientset(retainedPVC())
				reconcileTwice(t, NewReconciler(d, k, "ns", testProfiles()), "env")
				got := getNamed(t, d, "env")
				if textNested(got.Object, statusField, "fenceState") != tc.fence ||
					readyReason(got) != tc.reason || conditionTrue(got, "Ready") ||
					textNested(got.Object, "status", "lifecycleOperation", "phase") != phase {
					t.Fatalf("status = %v", got.Object["status"])
				}
				for _, action := range k.Actions() {
					if action.GetVerb() != "get" && action.GetVerb() != "list" &&
						action.GetVerb() != "watch" {
						t.Fatalf("replacement touched runtime resources: %v", action)
					}
				}
			})
		}
	}
}

func readyReason(o *unstructured.Unstructured) string {
	conds, _, _ := unstructured.NestedSlice(o.Object, "status", "conditions")
	for _, raw := range conds {
		if m, ok := raw.(map[string]any); ok && text(m, "type") == "Ready" {
			return text(m, "reason")
		}
	}
	return ""
}
