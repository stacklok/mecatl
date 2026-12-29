package provider

import (
	"context"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"

	executionv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/execution/v1"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
)

func catalogData(t *testing.T, specs ...ProfileSpec) (map[string]string, []string) {
	t.Helper()
	entries := map[string]TemplateRevision{}
	revisions := make([]string, 0, len(specs))
	for _, spec := range specs {
		revision := fixtureRevision(t, spec)
		entries[revision] = TemplateRevision{Execution: spec}
		revisions = append(revisions, revision)
	}
	_, path := templateFixture(t, entries, revisions[0])
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return map[string]string{templatesDataKey: string(body)}, revisions
}

func templatesConfigMap(data map[string]string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "templates", Namespace: "ns"},
		Data:       data,
	}
}

func eventually(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestTemplateWatchConvergesOnConfigMapChanges(t *testing.T) {
	base := testProfiles().current().byName["go"].Spec
	added := base
	added.Image = strings.Replace(base.Image, "aaaa", "bbbb", 1)
	initial, revisions := catalogData(t, base)
	grown, grownRevisions := catalogData(t, base, added)
	k := kubefake.NewClientset(templatesConfigMap(initial))
	diag := &recordedDiagnostics{}
	w, err := WatchTemplateConfigMap(t.Context(), k, "ns", "templates", diag)
	if err != nil {
		t.Fatal(err)
	}
	p := w.Profiles()
	if _, ok := p.selectRevision("go", revisions[0]); !ok {
		t.Fatal("initial catalog not loaded")
	}
	var changes atomic.Int32
	w.OnChange(func(context.Context) { changes.Add(1) })
	cms := k.CoreV1().ConfigMaps("ns")
	update := func(data map[string]string) {
		t.Helper()
		_, err := cms.Update(t.Context(), templatesConfigMap(data), metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	}
	update(grown)
	eventually(t, func() bool {
		_, ok := p.getRevision("go", grownRevisions[1])
		return ok && changes.Load() == 1
	})
	invalid := map[string]string{templatesDataKey: "profiles:\n  go: {}\n"}
	update(invalid)
	eventually(t, func() bool { return diag.logged("catalog rejected") })
	if err := cms.Delete(t.Context(), "templates", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	eventually(t, func() bool { return diag.logged("catalog deleted") })
	if _, ok := p.getRevision("go", grownRevisions[1]); !ok || changes.Load() != 1 {
		t.Fatalf("invalid or deleted catalog replaced the snapshot: %d changes", changes.Load())
	}
}

func TestTemplateWatchLoadsHistoryFromTheSameConfigMap(t *testing.T) {
	base := testProfiles().current().byName["go"].Spec
	data, _ := catalogData(t, base)
	data[historyDataKey] = string(historyData(t, base))
	k := kubefake.NewClientset(templatesConfigMap(data))
	w, err := WatchTemplateConfigMap(t.Context(), k, "ns", "templates", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := w.Profiles().historyRecipe(testEnvironment()); !ok {
		t.Fatal("lifetime.json history not loaded from the catalog ConfigMap")
	}
}

func TestTemplateWatchRefusesToStartWithoutAValidCatalog(t *testing.T) {
	for name, tc := range map[string]struct {
		objects []runtime.Object
		want    string
	}{
		"missing": {want: "not found"},
		"invalid": {
			objects: []runtime.Object{templatesConfigMap(map[string]string{
				templatesDataKey: "profiles:\n  go: {}\n",
			})},
			want: "decode execution templates",
		},
		"no templates key": {
			objects: []runtime.Object{templatesConfigMap(map[string]string{})},
			want:    "has no templates.yaml",
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			k := kubefake.NewClientset(tc.objects...)
			_, err := WatchTemplateConfigMap(ctx, k, "ns", "templates", nil)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCreationForARevisionMissingFromTheSnapshotIsRetryable(t *testing.T) {
	base := testProfiles().current().byName["go"].Spec
	added := base
	added.Image = strings.Replace(base.Image, "aaaa", "bbbb", 1)
	initial, _ := catalogData(t, base)
	grown, revisions := catalogData(t, base, added)
	profiles := testProfiles()
	current, err := parseCatalogData(initial)
	if err != nil {
		t.Fatal(err)
	}
	profiles.catalog.Store(current)
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			ExecutionEnvironmentGVR: "ExecutionEnvironmentList",
		},
	)
	store := NewStore(client, "ns", profiles)
	owner := kubernetes.Owner{Issuer: "issuer", Subject: "subject"}
	ensure := func() error {
		_, err := store.EnsurePendingOwnedRevision(
			t.Context(),
			"client",
			ownerHash(owner),
			owner,
			"binding",
			"go",
			revisions[1],
			"fingerprint",
			"operation",
			nil,
		)
		return err
	}
	err = ensure()
	if !codeIs(err, kubernetes.CodeNotReady) || !err.(*kubernetes.Error).Retryable {
		t.Fatalf("unknown revision: %v", err)
	}
	next, err := parseCatalogData(grown)
	if err != nil {
		t.Fatal(err)
	}
	profiles.catalog.Store(next)
	if err := ensure(); err != nil {
		t.Fatalf("creation after the catalog converged: %v", err)
	}
}

func TestEnqueueAllRequeuesEveryCachedEnvironment(t *testing.T) {
	r := NewReconciler(nil, nil, "ns", testProfiles())
	t.Cleanup(r.queue.ShutDown)
	store := cache.NewStore(cache.MetaNamespaceKeyFunc)
	for _, name := range []string{"a", "b"} {
		env := testEnvironment()
		env.SetName(name)
		if err := store.Add(env); err != nil {
			t.Fatal(err)
		}
	}
	r.upgrades.environments = store
	r.EnqueueAll()
	if r.queue.Len() != 0 {
		t.Fatal("enqueued before the reconciler was ready")
	}
	r.ready.Store(true)
	r.EnqueueAll()
	if r.queue.Len() != 2 {
		t.Fatalf("queue length = %d", r.queue.Len())
	}
}

func TestTemplateRPCsRefuseARevisionMissingFromTheSnapshotAsRetryable(t *testing.T) {
	base := testProfiles().current().byName["go"].Spec
	deprecated, missing := base, base
	deprecated.Image = strings.Replace(base.Image, "aaaa", "bbbb", 1)
	missing.Image = strings.Replace(base.Image, "aaaa", "cccc", 1)
	baseRevision := fixtureRevision(t, base)
	deprecatedRevision := fixtureRevision(t, deprecated)
	fixture, _ := templateFixture(t, map[string]TemplateRevision{
		baseRevision:       {Execution: base},
		deprecatedRevision: {Execution: deprecated, Deprecated: true},
	}, baseRevision)
	profiles := testProfiles()
	profiles.catalog.Store(fixture.current())
	const clientID = "spiffe://cluster/ns/allowed"
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			ExecutionEnvironmentGVR: "ExecutionEnvironmentList",
		},
	)
	h := NewHandler(
		HandlerConfig{Clients: map[string]ClientPolicy{
			clientID: {MayAttestOwner: true, ExecutionTemplates: []string{"go"}},
		}},
		NewStore(client, "ns", profiles),
	)
	for revision, want := range map[string]*executionv1.ErrorDetail{
		baseRevision:                nil,
		fixtureRevision(t, missing): {Code: string(kubernetes.CodeNotReady), Retryable: true},
		deprecatedRevision:          {Code: string(kubernetes.CodeNotFound)},
	} {
		selector := &executionv1.TemplateSelector{Id: "go", Revision: revision}
		_, ensureErr := h.EnsureTemplate(
			authenticatedContext(clientID),
			&executionv1.EnsureTemplateRequest{
				BindingId:   "binding-" + revision[3:11],
				Template:    selector,
				Owner:       &executionv1.Owner{Issuer: "issuer", Subject: "alice"},
				OperationId: "op-" + revision[3:11],
			},
		)
		_, validateErr := h.ValidateTemplate(
			authenticatedContext(clientID),
			&executionv1.ValidateTemplateRequest{Template: selector},
		)
		for _, err := range []error{ensureErr, validateErr} {
			if want == nil {
				if err != nil {
					t.Fatalf("selectable revision refused: %v", err)
				}
				continue
			}
			details := status.Convert(err).Details()
			if len(details) != 1 {
				t.Fatalf("%s: err = %v", revision, err)
			}
			detail := details[0].(*executionv1.ErrorDetail)
			if detail.GetCode() != want.GetCode() || detail.GetRetryable() != want.GetRetryable() {
				t.Fatalf("%s: detail = %v", revision, detail)
			}
		}
	}
}

func TestCatalogChangedWarnsAboutMissingClassesWithoutBlocking(t *testing.T) {
	for name, tc := range map[string]struct {
		objects []runtime.Object
		warned  bool
	}{
		"present": {
			objects: []runtime.Object{
				&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "sandboxed"}},
				&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}},
			},
		},
		"missing": {warned: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := NewReconciler(nil, kubefake.NewClientset(tc.objects...), "ns", testProfiles())
			t.Cleanup(r.queue.ShutDown)
			diag := &recordedDiagnostics{}
			r.diagnostics = diag
			environments := cache.NewStore(cache.MetaNamespaceKeyFunc)
			if err := environments.Add(testEnvironment()); err != nil {
				t.Fatal(err)
			}
			r.upgrades.environments = environments
			r.ready.Store(true)
			r.CatalogChanged(t.Context())
			if r.queue.Len() != 1 {
				t.Fatalf("queue length = %d", r.queue.Len())
			}
			if got := diag.logged("unavailable cluster classes"); got != tc.warned {
				t.Fatalf("warned = %v, records = %v", got, diag.records)
			}
		})
	}
}
