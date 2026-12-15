package provider

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	storagev1 "k8s.io/api/storage/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestReconcileRefusesForeignExistingPVCWithoutPersistingUID(t *testing.T) {
	ctx := context.Background()
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	foreign := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "workspace-test", Namespace: "ns", UID: types.UID("foreign"), Labels: map[string]string{"execution.mecatl.dev/environment": env.GetName(), "execution.mecatl.dev/revision": "rev"}}}
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset(foreign)
	r := NewReconciler(d, k, "ns", testProfiles())
	if err := r.Reconcile(ctx, env.GetName()); err == nil {
		t.Fatal("foreign PVC ownership mismatch was not returned")
	}
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if uid := textNested(got.Object, "status", "pvc", "uid"); uid != "" {
		t.Fatalf("foreign PVC UID persisted as authoritative: %q", uid)
	}
	pods, err := k.CoreV1().Pods("ns").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 0 {
		t.Fatalf("executor created over foreign PVC: pods=%d err=%v", len(pods.Items), err)
	}
}

func TestReconcileCreatesTokenlessNonRootPodAndRetainedPVC(t *testing.T) {
	ctx := context.Background()
	env := testEnvironment()
	scheme := runtime.NewScheme()
	d := dynamicfake.NewSimpleDynamicClient(scheme, env)
	k := kubefake.NewSimpleClientset()
	r := NewReconciler(d, k, "ns", testProfiles())
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	pvcs, _ := k.CoreV1().PersistentVolumeClaims("ns").List(ctx, metav1.ListOptions{})
	if len(pvcs.Items) != 1 {
		t.Fatalf("pvcs=%d", len(pvcs.Items))
	}
	if len(pvcs.Items[0].OwnerReferences) != 0 {
		t.Fatal("PVC must not have owner reference")
	}
	pods, _ := k.CoreV1().Pods("ns").List(ctx, metav1.ListOptions{})
	if len(pods.Items) != 1 {
		t.Fatalf("pods=%d", len(pods.Items))
	}
	p := pods.Items[0]
	if p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken {
		t.Fatal("service account token mounted")
	}
	if p.Spec.SecurityContext == nil || p.Spec.SecurityContext.RunAsNonRoot == nil || !*p.Spec.SecurityContext.RunAsNonRoot {
		t.Fatal("pod is not non-root")
	}
	c := p.Spec.Containers[0]
	if c.SecurityContext == nil || c.SecurityContext.ReadOnlyRootFilesystem == nil || !*c.SecurityContext.ReadOnlyRootFilesystem || c.SecurityContext.AllowPrivilegeEscalation == nil || *c.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("container security context is not hardened")
	}
	if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != "sandboxed" || c.Resources.Requests.Cpu().IsZero() || c.Resources.Requests.Memory().IsZero() || c.Resources.Requests.StorageEphemeral().IsZero() || c.Resources.Limits.StorageEphemeral().IsZero() {
		t.Fatal("runtime class or resource bounds are missing")
	}
	if p.Spec.Volumes[1].EmptyDir == nil || p.Spec.Volumes[1].EmptyDir.SizeLimit == nil || p.Spec.Volumes[1].EmptyDir.SizeLimit.String() != "256Mi" {
		t.Fatal("tmp volume is not profile-bounded")
	}
}

func TestExecutorAppliesAndValidatesProfileScheduling(t *testing.T) {
	ctx := t.Context()
	env := testEnvironment()
	profiles := testProfiles()
	profile, _ := profiles.get("go")
	seconds := int64(60)
	profile.Spec.NodeSelector = map[string]string{"node.kubernetes.io/instance-type": "worker"}
	profile.Spec.Tolerations = []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpEqual, Value: "build", Effect: corev1.TaintEffectNoSchedule}, {Key: "drain", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &seconds}}
	revision := fixtureRevision(t, profile.Spec)
	profile.Digest = "sha256:" + revision[3:]
	profiles.revisions["go"] = map[string]resolvedProfile{revision: profile}
	profiles.eligibility["go"] = map[string]TemplatePolicy{revision: {}}
	profiles.defaultRevision["go"] = revision
	env.Object["spec"].(map[string]any)["templateRevision"] = revision
	env.Object["spec"].(map[string]any)["templateDigest"] = profile.Digest
	k := kubefake.NewSimpleClientset()
	r := NewReconciler(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env), k, "ns", profiles)
	for range 2 {
		if err := r.Reconcile(ctx, env.GetName()); err != nil {
			t.Fatal(err)
		}
	}
	pod, err := k.CoreV1().Pods("ns").Get(ctx, "executor-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	defaultSeconds := int64(300)
	defaultSuffix := []corev1.Toleration{
		{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &defaultSeconds},
		{Key: "node.kubernetes.io/unreachable", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute, TolerationSeconds: &defaultSeconds},
	}
	if !reflect.DeepEqual(pod.Spec.NodeSelector, profile.Spec.NodeSelector) || !reflect.DeepEqual(pod.Spec.Tolerations, append(append([]corev1.Toleration(nil), profile.Spec.Tolerations...), defaultSuffix...)) {
		t.Fatalf("scheduling not applied: %+v", pod.Spec)
	}
	legacy := pod.DeepCopy()
	legacy.Spec.Tolerations = append([]corev1.Toleration(nil), profile.Spec.Tolerations...)
	if err := validatePod(env, profile, testPodInputs(profiles, pod), legacy); err != nil {
		t.Fatalf("pre-default Pod rejected: %v", err)
	}
	custom := pod.DeepCopy()
	custom.Spec.Tolerations[2].TolerationSeconds = new(int64(600))
	custom.Spec.Tolerations[3].TolerationSeconds = new(int64(600))
	if err := validatePod(env, profile, testPodInputs(profiles, pod), custom); err != nil {
		t.Fatalf("older Pod with cluster default duration rejected: %v", err)
	}
	if _, err := k.CoreV1().Pods("ns").Update(ctx, custom, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatalf("older Pod with cluster defaults became unavailable: %v", err)
	}
	withoutProfileTolerations := profile
	withoutProfileTolerations.Spec.Tolerations = nil
	withoutProfileDefaults := pod.DeepCopy()
	withoutProfileDefaults.Spec.Tolerations = append([]corev1.Toleration(nil), custom.Spec.Tolerations[2:]...)
	inputs := testPodInputs(profiles, pod)
	err = validatePod(env, withoutProfileTolerations, inputs, withoutProfileDefaults)
	if err != nil {
		t.Fatalf("older Pod with no profile tolerations and cluster defaults rejected: %v", err)
	}
	for name, mutate := range map[string]func(*corev1.Pod){
		"unexpected toleration": func(p *corev1.Pod) {
			p.Spec.Tolerations = append(p.Spec.Tolerations, corev1.Toleration{Key: "injected", Operator: corev1.TolerationOpExists})
		},
		"changed default operator":  func(p *corev1.Pod) { p.Spec.Tolerations[2].Operator = corev1.TolerationOpEqual },
		"changed default value":     func(p *corev1.Pod) { p.Spec.Tolerations[2].Value = "injected" },
		"excessive default seconds": func(p *corev1.Pod) { p.Spec.Tolerations[2].TolerationSeconds = new(int64(86401)) },
		"changed selector":          func(p *corev1.Pod) { p.Spec.NodeSelector["injected"] = "true" },
		"injected affinity":         func(p *corev1.Pod) { p.Spec.Affinity = &corev1.Affinity{} },
	} {
		t.Run(name, func(t *testing.T) {
			changed := pod.DeepCopy()
			mutate(changed)
			if err := validatePod(env, profile, testPodInputs(profiles, pod), changed); err == nil {
				t.Fatal("unexpected scheduling mutation accepted")
			}
		})
	}
	for _, tc := range []struct {
		name       string
		configured corev1.Toleration
		want       int
	}{
		{"matching key and effect with Equal value", corev1.Toleration{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpEqual, Value: "other", Effect: corev1.TaintEffectNoExecute}, 2},
		{"wildcard key", corev1.Toleration{Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoExecute}, 3},
		{"wrong effect", corev1.Toleration{Key: "node.kubernetes.io/not-ready", Operator: corev1.TolerationOpExists, Effect: corev1.TaintEffectNoSchedule}, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := expectedPodTolerations([]corev1.Toleration{tc.configured})
			if len(got) != tc.want || got[0] != tc.configured {
				t.Fatalf("default admission matching: %+v", got)
			}
		})
	}
}

func TestExecutorRequiresDedicatedServiceAccount(t *testing.T) {
	for _, name := range []string{"", "default"} {
		t.Run(name, func(t *testing.T) {
			env := testEnvironment()
			k := kubefake.NewSimpleClientset()
			r := NewReconciler(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env), k, "ns", testProfiles().WithExecutorServiceAccount(name))
			if err := r.Reconcile(t.Context(), env.GetName()); err != nil {
				t.Fatal(err)
			}
			if err := r.Reconcile(t.Context(), env.GetName()); err == nil {
				t.Fatal("missing or default account accepted")
			}
			pods, err := k.CoreV1().Pods("ns").List(t.Context(), metav1.ListOptions{})
			if err != nil || len(pods.Items) != 0 {
				t.Fatalf("pod created without dedicated account: %v: %v", pods, err)
			}
		})
	}
}

func TestExecutorPullIdentity(t *testing.T) {
	ctx := t.Context()
	env := testEnvironment()
	profiles := testProfiles().WithExecutorServiceAccount("release-mecatl-execution-executor")
	profile, _ := profiles.get("go")
	profile.Spec.ImagePullSecrets = []string{"registry-one", "registry.two"}
	revision := fixtureRevision(t, profile.Spec)
	profile.Digest = "sha256:" + revision[3:]
	profiles.revisions["go"] = map[string]resolvedProfile{revision: profile}
	profiles.eligibility["go"] = map[string]TemplatePolicy{revision: {}}
	profiles.defaultRevision["go"] = revision
	env.Object["spec"].(map[string]any)["templateRevision"] = revision
	env.Object["spec"].(map[string]any)["templateDigest"] = profile.Digest
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	r := NewReconciler(d, k, "ns", profiles)
	for range 2 {
		if err := r.Reconcile(ctx, env.GetName()); err != nil {
			t.Fatal(err)
		}
	}
	pod, err := k.CoreV1().Pods("ns").Get(ctx, "executor-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if pod.Spec.ServiceAccountName != profiles.executorServiceAccount || pod.Spec.AutomountServiceAccountToken == nil || *pod.Spec.AutomountServiceAccountToken || len(pod.Spec.ImagePullSecrets) != 2 || pod.Spec.ImagePullSecrets[0].Name != "registry-one" || pod.Spec.ImagePullSecrets[1].Name != "registry.two" {
		t.Fatalf("executor pull identity: %+v", pod.Spec)
	}
	for name, mutate := range map[string]func(*corev1.Pod){
		"default account":  func(p *corev1.Pod) { p.Spec.ServiceAccountName = "default" },
		"provider account": func(p *corev1.Pod) { p.Spec.ServiceAccountName = "release-mecatl-execution" },
		"token enabled":    func(p *corev1.Pod) { yes := true; p.Spec.AutomountServiceAccountToken = &yes },
		"injected secret": func(p *corev1.Pod) {
			p.Spec.ImagePullSecrets = append(p.Spec.ImagePullSecrets, corev1.LocalObjectReference{Name: "injected"})
		},
		"missing secret": func(p *corev1.Pod) { p.Spec.ImagePullSecrets = p.Spec.ImagePullSecrets[:1] },
		"reordered": func(p *corev1.Pod) {
			p.Spec.ImagePullSecrets[0], p.Spec.ImagePullSecrets[1] = p.Spec.ImagePullSecrets[1], p.Spec.ImagePullSecrets[0]
		},
	} {
		t.Run(name, func(t *testing.T) {
			changed := pod.DeepCopy()
			mutate(changed)
			if err := validatePod(env, profile, testPodInputs(profiles, pod), changed); err == nil {
				t.Fatal("anomalous Pod adopted")
			}
		})
	}
	profile.Spec.ImagePullSecrets = nil
	if err := validatePod(env, profile, testPodInputs(profiles, pod), pod); err == nil {
		t.Fatal("omitted pull list accepted injected secrets")
	}
	pod.Spec.ServiceAccountName = "default"
	if _, err := k.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err == nil {
		t.Fatal("reconciliation adopted default account")
	}
}

func TestExecutorPullTemplateRevisionMismatchDoesNotAllocate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		drift string
	}{
		{name: "pull secrets", drift: "    imagePullSecrets: [registry]\n"},
		{name: "scheduling", drift: "    nodeSelector: {node.kubernetes.io/instance-type: worker}\n    tolerations: [{key: dedicated, operator: Equal, value: build, effect: NoSchedule}]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "templates.yaml")
			load := func(content string) *Profiles {
				t.Helper()
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
				profiles, err := loadTemplateProfileFixture(path)
				if err != nil {
					t.Fatal(err)
				}
				return profiles.WithExecutorServiceAccount("release-executor")
			}
			original := load(validProfileYAML())
			old, _ := original.get("go")
			changed := load(validProfileYAML() + tc.drift)
			current, _ := changed.get("go")
			if current.Digest == old.Digest {
				t.Fatal("changed profile digest did not differ")
			}
			env := testEnvironment()
			env.SetFinalizers([]string{environmentFinalizer})
			if err := unstructured.SetNestedField(env.Object, original.defaultRevision["go"], "spec", "templateRevision"); err != nil {
				t.Fatal(err)
			}
			if err := unstructured.SetNestedField(env.Object, old.Digest, "spec", "templateDigest"); err != nil {
				t.Fatal(err)
			}
			d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
			k := kubefake.NewSimpleClientset()
			if err := NewReconciler(d, k, "ns", changed).Reconcile(t.Context(), env.GetName()); err != nil {
				t.Fatal(err)
			}
			got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(t.Context(), env.GetName(), metav1.GetOptions{})
			if err != nil || conditionTrue(got, "Ready") || textNested(got.Object, "status", "pod", "uid") != "" || textNested(got.Object, "spec", "templateDigest") != old.Digest || textNested(got.Object, "spec", "templateRevision") != original.defaultRevision["go"] {
				t.Fatalf("old profile was adopted or changed: %v: %v", got, err)
			}
			pods, err := k.CoreV1().Pods("ns").List(t.Context(), metav1.ListOptions{})
			if err != nil || len(pods.Items) != 0 {
				t.Fatalf("Pod created for stale profile: %v: %v", pods, err)
			}
			pvcs, err := k.CoreV1().PersistentVolumeClaims("ns").List(t.Context(), metav1.ListOptions{})
			if err != nil || len(pvcs.Items) != 0 {
				t.Fatalf("PVC created for stale profile: %v: %v", pvcs, err)
			}
		})
	}
}

func TestAdmissionInjectedPullSecretFailsClosed(t *testing.T) {
	ctx := t.Context()
	env := testEnvironment()
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	k.PrependReactor("create", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		pod := action.(k8stesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: "injected"}}
		return true, pod, nil
	})
	r := NewReconciler(d, k, "ns", testProfiles())
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err == nil {
		t.Fatal("admission-injected Secret adopted")
	}
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil || conditionTrue(got, "Ready") || textNested(got.Object, "status", "pod", "uid") != "" {
		t.Fatalf("injected Pod became authoritative: %v: %v", got, err)
	}
}

func TestTerminatingPodIsUnavailableDuringReconcile(t *testing.T) {
	ctx := t.Context()
	env := testEnvironment()
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	r := NewReconciler(d, k, "ns", testProfiles())
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	pod, err := k.CoreV1().Pods("ns").Get(ctx, "executor-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if _, err := k.CoreV1().Pods("ns").Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err == nil {
		t.Fatal("terminating Pod was not rejected")
	}
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if conditionTrue(got, "Ready") {
		t.Fatalf("terminating pod remained ready: %v", got.Object["status"])
	}
}

func TestRepeatedReconcileDoesNotRewriteUnchangedStatus(t *testing.T) {
	ctx := context.Background()
	env := testEnvironment()
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	r := NewReconciler(d, k, "ns", testProfiles())
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	writes := statusUpdateCount(d.Actions())
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	transition := conditionTransition(got, "Ready")
	if transition == "" {
		t.Fatal("Ready condition has no transition timestamp")
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	if extra := statusUpdateCount(d.Actions()) - writes; extra != 0 {
		t.Fatalf("unchanged reconcile performed %d status writes", extra)
	}
	got, err = d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if current := conditionTransition(got, "Ready"); current != transition {
		t.Fatalf("lastTransitionTime changed from %q to %q", transition, current)
	}

	pods, err := k.CoreV1().Pods("ns").List(ctx, metav1.ListOptions{})
	if err != nil || len(pods.Items) != 1 {
		t.Fatalf("pods=%d err=%v", len(pods.Items), err)
	}
	pod := pods.Items[0].DeepCopy()
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
	if _, err := k.CoreV1().Pods("ns").UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	got, err = d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !conditionTrue(got, "Ready") {
		t.Fatalf("Ready did not follow Pod readiness: %v", got.Object["status"])
	}
	if statusUpdateCount(d.Actions()) != writes+1 {
		t.Fatalf("status writes=%d, want %d", statusUpdateCount(d.Actions()), writes+1)
	}
}

func TestLostPVCFencesWithoutProvisioningAnotherVolume(t *testing.T) {
	ctx := t.Context()
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	r := NewReconciler(d, k, "ns", testProfiles())
	t.Cleanup(r.queue.ShutDown)
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	pvcs, pods := k.CoreV1().PersistentVolumeClaims("ns"), k.CoreV1().Pods("ns")
	pvc, err := pvcs.Get(ctx, "workspace-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pvc.Status.Phase = corev1.ClaimLost
	if _, err := pvcs.UpdateStatus(ctx, pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	pod, err := pods.Get(ctx, "executor-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	ready := corev1.PodCondition{Type: corev1.PodReady, Status: corev1.ConditionTrue}
	pod.Status.Conditions = []corev1.PodCondition{ready}
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, env.GetName())

	if err := pvcs.Delete(ctx, pvc.Name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	k.ClearActions()
	for range 2 {
		if err := r.Reconcile(ctx, env.GetName()); err != nil {
			t.Fatal(err)
		}
	}
	requireFenced(t, d, env.GetName())
	for _, action := range k.Actions() {
		if action.GetVerb() == "create" {
			t.Fatalf("fenced environment provisioned %s", action.GetResource().Resource)
		}
	}
}

func requireFenced(t *testing.T, d dynamic.Interface, name string) {
	t.Helper()
	res := d.Resource(ExecutionEnvironmentGVR).Namespace("ns")
	got, err := res.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	fence := textNested(got.Object, statusField, "fenceState")
	if fence != fenceUnknown || conditionTrue(got, "Ready") {
		t.Fatalf("environment is not fenced: %v", got.Object[statusField])
	}
}

func TestRecoveredLostVolumeStopsFencing(t *testing.T) {
	ctx := t.Context()
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset()
	k.PrependReactor("create", "*", func(action k8stesting.Action) (bool, runtime.Object, error) {
		obj := action.(k8stesting.CreateAction).GetObject().(metav1.Object)
		obj.SetUID(types.UID(obj.GetName() + "-uid"))
		return false, nil, nil
	})
	r := NewReconciler(d, k, "ns", testProfiles())
	t.Cleanup(r.queue.ShutDown)
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	pvcs := k.CoreV1().PersistentVolumeClaims("ns")
	pvc, err := pvcs.Get(ctx, "workspace-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pvc.Status.Phase = corev1.ClaimLost
	if _, err := pvcs.UpdateStatus(ctx, pvc, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	if err := r.Reconcile(ctx, env.GetName()); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, env.GetName())

	res := d.Resource(ExecutionEnvironmentGVR).Namespace("ns")
	got, err := res.Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	_ = unstructured.SetNestedField(got.Object, fenceHealthy, statusField, "fenceState")
	_ = unstructured.SetNestedMap(got.Object, map[string]any{
		"podUID": textNested(got.Object, statusField, "pod", "uid"),
		"pvcUID": textNested(got.Object, statusField, "pvc", "uid"),
		"epoch":  intNested(got.Object, statusField, "epoch"),
	}, statusField, "terminationProof")
	if _, err := res.UpdateStatus(ctx, got, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	_ = r.Reconcile(ctx, env.GetName())
	got, err = res.Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if fence := textNested(got.Object, statusField, "fenceState"); fence != fenceHealthy {
		t.Fatalf("recovered lost volume fenced again: %q", fence)
	}
}

func TestRuntimeStatusKeepsAConcurrentFence(t *testing.T) {
	ctx := t.Context()
	observed := testEnvironment()
	fenced := observed.DeepCopy()
	_ = unstructured.SetNestedField(fenced.Object, fenceUnknown, statusField, "fenceState")
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), fenced)
	r := NewReconciler(d, kubefake.NewSimpleClientset(), "ns", testProfiles())
	t.Cleanup(r.queue.ShutDown)
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "workspace-test"}}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "executor-test"}}
	if err := r.updateRuntimeStatus(ctx, observed, pvc, pod, true, false, ""); err != nil {
		t.Fatal(err)
	}
	requireFenced(t, d, observed.GetName())
}

func TestRuntimeAndRelevantStatusUpdatesEnqueue(t *testing.T) {
	r := NewReconciler(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), kubefake.NewSimpleClientset(), "ns", testProfiles())
	r.enqueueRuntime(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"execution.mecatl.dev/environment": "exec-pod"}}})
	r.enqueueRuntime(&corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"execution.mecatl.dev/environment": "exec-pvc"}}})
	if r.queue.Len() != 2 {
		t.Fatalf("runtime queue length=%d", r.queue.Len())
	}

	oldEnv := testEnvironment()
	newEnv := oldEnv.DeepCopy()
	_ = unstructured.SetNestedField(newEnv.Object, "FenceUnknown", "status", "fenceState")
	r.enqueueUpdate(oldEnv, newEnv)
	if r.queue.Len() != 3 {
		t.Fatalf("relevant status update was not queued: len=%d", r.queue.Len())
	}
	lifecycle := newEnv.DeepCopy()
	_ = unstructured.SetNestedMap(lifecycle.Object, map[string]any{"id": "retire", "phase": "Quiescing"}, "status", "lifecycleOperation")
	lifecycleQueue := NewReconciler(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), kubefake.NewSimpleClientset(), "ns", testProfiles())
	lifecycleQueue.enqueueUpdate(newEnv, lifecycle)
	if lifecycleQueue.queue.Len() != 1 {
		t.Fatalf("lifecycle start was not queued: len=%d", lifecycleQueue.queue.Len())
	}
	advanced := lifecycle.DeepCopy()
	_ = unstructured.SetNestedField(advanced.Object, "WaitingForTermination", "status", "lifecycleOperation", "phase")
	phaseQueue := NewReconciler(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()), kubefake.NewSimpleClientset(), "ns", testProfiles())
	phaseQueue.enqueueUpdate(lifecycle, advanced)
	if phaseQueue.queue.Len() != 1 {
		t.Fatalf("lifecycle phase change was not queued: len=%d", phaseQueue.queue.Len())
	}
	controllerStatus := advanced.DeepCopy()
	_ = unstructured.SetNestedField(controllerStatus.Object, "pod", "status", "pod", "name")
	r.enqueueUpdate(advanced, controllerStatus)
	if r.queue.Len() != 3 {
		t.Fatalf("controller-owned status update was queued: len=%d", r.queue.Len())
	}
}

func statusUpdateCount(actions []k8stesting.Action) int {
	count := 0
	for _, action := range actions {
		if action.GetVerb() == "update" && action.GetSubresource() == "status" {
			count++
		}
	}
	return count
}

func conditionTransition(env *unstructured.Unstructured, name string) string {
	conditions, _, _ := unstructured.NestedSlice(env.Object, "status", "conditions")
	for _, value := range conditions {
		condition, ok := value.(map[string]any)
		if ok && text(condition, "type") == name {
			return text(condition, "lastTransitionTime")
		}
	}
	return ""
}

func TestStartupIgnoresLegacyOperationLease(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	env := testEnvironment()
	expired := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	lease := map[string]any{"id": "old", "operation": "file.replace", "expiresAt": expired}
	_ = unstructured.SetNestedMap(env.Object, lease, "status", "activeOperation")
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	r := NewReconciler(d, profileResourceClient(), "ns", testProfiles())
	peer := NewReconciler(d, profileResourceClient(), "ns", testProfiles())
	if r.Ready() || peer.Ready() {
		t.Fatal("reconciler reported ready before cache synchronization")
	}
	if err := r.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if err := peer.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	if !r.Ready() || !peer.Ready() {
		t.Fatal("reconcilers did not report ready after cache synchronization")
	}
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(ctx, env.GetName(), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if textNested(got.Object, "status", "fenceState") != "Healthy" {
		t.Fatalf("startup fenced on a legacy operation lease: status=%v", got.Object["status"])
	}
}
func TestProfilePreflightSkipsUnusedHistoricalClass(t *testing.T) {
	registry := testProfiles()
	revision := registry.defaultRevision["go"]
	historical := registry.revisions["go"][revision]
	historical.Spec.RuntimeClassName = "retired-runtime"
	historical.Spec.StorageClass = "retired-storage"
	registry.revisions["go"]["historical"] = historical
	registry.eligibility["go"]["historical"] = TemplatePolicy{Deprecated: true}
	client := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"})
	if err := NewReconciler(client, profileResourceClient(), "ns", registry).preflightProfiles(t.Context()); err != nil {
		t.Fatalf("unused history prevented startup: %v", err)
	}
	env := testEnvironment()
	if err := unstructured.SetNestedField(env.Object, "historical", "spec", "templateRevision"); err != nil {
		t.Fatal(err)
	}
	client = dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	if err := NewReconciler(client, profileResourceClient(), "ns", registry).preflightProfiles(t.Context()); err == nil || !strings.Contains(err.Error(), `RuntimeClass "retired-runtime" unavailable`) {
		t.Fatalf("allocated history missing runtime class: %v", err)
	}
}

func TestProfilePreflightDeduplicatesClassesAfterValidatingEveryAllocation(t *testing.T) {
	for _, failure := range []string{"", "runtimeclasses", "storageclasses", "templateDigest", "templateRevision"} {
		t.Run("failure="+failure, func(t *testing.T) {
			registry := testProfiles()
			historical := registry.byName["go"]
			historical.Spec.RuntimeClassName = "retired-runtime"
			historical.Spec.StorageClass = "retired-storage"
			registry.revisions["go"]["historical"] = historical
			registry.eligibility["go"]["historical"] = TemplatePolicy{Deprecated: true}
			objects := make([]runtime.Object, 1000)
			for i := range objects {
				env := testEnvironment()
				env.SetName(fmt.Sprintf("exec-%04d", i))
				if i >= 500 {
					if err := unstructured.SetNestedField(env.Object, "historical", "spec", "templateRevision"); err != nil {
						t.Fatal(err)
					}
				}
				if i == len(objects)-1 && strings.HasPrefix(failure, "template") {
					if err := unstructured.SetNestedField(env.Object, "invalid", "spec", failure); err != nil {
						t.Fatal(err)
					}
				}
				objects[i] = env
			}
			kube := profileResourceClient()
			if failure != "runtimeclasses" {
				if err := kube.Tracker().Add(&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "retired-runtime"}}); err != nil {
					t.Fatal(err)
				}
			}
			if failure != "storageclasses" {
				if err := kube.Tracker().Add(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "retired-storage"}}); err != nil {
					t.Fatal(err)
				}
			}
			client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), objects...)
			err := NewReconciler(client, kube, "ns", registry).preflightProfiles(t.Context())
			want := map[string]string{"runtimeclasses": `RuntimeClass "retired-runtime" unavailable`, "storageclasses": `StorageClass "retired-storage" unavailable`, "templateDigest": `retained allocation "exec-0999" has no matching template definition`, "templateRevision": `retained allocation "exec-0999" has no matching template definition`}[failure]
			if failure == "" && err != nil || failure != "" && (err == nil || !strings.Contains(err.Error(), want)) {
				t.Fatalf("preflight = %v, want %q", err, want)
			}
			gets := map[string]int{}
			for _, action := range kube.Actions() {
				get, ok := action.(k8stesting.GetAction)
				if !ok {
					t.Fatalf("unexpected action: %v", action)
				}
				gets[get.GetResource().Resource+"/"+get.GetName()]++
			}
			if failure == "" {
				wantGets := map[string]int{"runtimeclasses/sandboxed": 1, "runtimeclasses/retired-runtime": 1, "storageclasses/standard": 1, "storageclasses/retired-storage": 1}
				if !reflect.DeepEqual(gets, wantGets) {
					t.Fatalf("class GETs = %v, want %v", gets, wantGets)
				}
			}
			if strings.HasPrefix(failure, "template") && len(gets) != 0 {
				t.Fatalf("classes queried before validating all allocations: %v", gets)
			}
		})
	}
}

func TestInitializeRefusesMissingRuntimeClassBeforeCreatingPods(t *testing.T) {
	kube := kubefake.NewSimpleClientset(&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}})
	r := NewReconciler(dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(), map[schema.GroupVersionResource]string{ExecutionEnvironmentGVR: "ExecutionEnvironmentList"}), kube, "ns", testProfiles())
	err := r.Initialize(t.Context())
	if err == nil || !strings.Contains(err.Error(), `profile preflight: RuntimeClass "sandboxed" unavailable`) {
		t.Fatalf("Initialize error = %v", err)
	}
	if r.Ready() {
		t.Fatal("reconciler reported ready after failed profile preflight")
	}
	for _, action := range kube.Actions() {
		if action.GetVerb() == "create" && action.GetResource().Resource == "pods" {
			t.Fatal("profile preflight created a Pod")
		}
	}
}

func TestInitializeRefusesRuntimeClassScheduling(t *testing.T) {
	for name, scheduling := range map[string]*nodev1.Scheduling{
		"selector":   {NodeSelector: map[string]string{"pool": "workers"}},
		"toleration": {Tolerations: []corev1.Toleration{{Key: "dedicated", Operator: corev1.TolerationOpExists}}},
	} {
		t.Run(name, func(t *testing.T) {
			kube := kubefake.NewSimpleClientset(
				&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "sandboxed"}, Scheduling: scheduling},
				&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}},
			)
			r := NewReconciler(dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), testEnvironment()), kube, "ns", testProfiles())
			if err := r.Initialize(t.Context()); err == nil || !strings.Contains(err.Error(), `RuntimeClass "sandboxed" must not define scheduling`) || r.Ready() {
				t.Fatalf("preflight accepted RuntimeClass scheduling: ready=%v error=%v", r.Ready(), err)
			}
			for _, action := range kube.Actions() {
				if action.GetVerb() == "create" && action.GetResource().Resource == "pods" {
					t.Fatal("preflight created a Pod")
				}
			}
		})
	}
}

func profileResourceClient() *kubefake.Clientset {
	return kubefake.NewSimpleClientset(
		&nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "sandboxed"}},
		&storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: "standard"}},
	)
}

func TestRevokedTemplateStopsExecutorWithoutDeletingRetainedPVC(t *testing.T) {
	env := testEnvironment()
	env.SetFinalizers([]string{environmentFinalizer})
	registry := testProfiles()
	registry.eligibility["go"][registry.defaultRevision["go"]] = TemplatePolicy{Revoked: true}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "executor-test", Namespace: "ns", UID: types.UID("pod-uid"), OwnerReferences: []metav1.OwnerReference{{APIVersion: env.GetAPIVersion(), Kind: env.GetKind(), Name: env.GetName(), UID: env.GetUID(), Controller: new(true)}}}}
	pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "workspace-test", Namespace: "ns"}}
	if err := unstructured.SetNestedField(env.Object, "pod-uid", "status", "pod", "uid"); err != nil {
		t.Fatal(err)
	}
	if err := unstructured.SetNestedField(env.Object, pod.Name, "status", "pod", "name"); err != nil {
		t.Fatal(err)
	}
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	k := kubefake.NewSimpleClientset(pod, pvc)
	r := NewReconciler(d, k, "ns", registry)
	if err := r.Reconcile(t.Context(), env.GetName()); err != nil {
		t.Fatal(err)
	}
	if _, err := k.CoreV1().Pods("ns").Get(t.Context(), pod.Name, metav1.GetOptions{}); err == nil {
		t.Fatal("revoked executor Pod was not stopped")
	}
	if _, err := k.CoreV1().PersistentVolumeClaims("ns").Get(t.Context(), pvc.Name, metav1.GetOptions{}); err != nil {
		t.Fatalf("retained workspace was removed: %v", err)
	}
	got, err := d.Resource(ExecutionEnvironmentGVR).Namespace("ns").Get(t.Context(), env.GetName(), metav1.GetOptions{})
	if err != nil || conditionTrue(got, "Ready") {
		t.Fatalf("revoked environment remained ready: %v, %v", got, err)
	}
}

func testProfiles() *Profiles {
	spec := ProfileSpec{Image: "example@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", StorageClass: "standard", StorageSize: "1Gi", CPURequest: "100m", MemoryRequest: "64Mi", CPULimit: "1", MemoryLimit: "1Gi", EphemeralStorageRequest: "64Mi", EphemeralStorageLimit: "1Gi", TmpSizeLimit: "256Mi", RuntimeClassName: "sandboxed", MaxFileBytes: 1024, MaxCommandBytes: 1024, MaxCommandDuration: time.Minute}
	spec.Capabilities = []string{"filesystem", "foreground-command"}
	profile, err := validateProfile("go", spec)
	if err != nil {
		panic(err)
	}
	revision, err := CanonicalTemplateRevision(spec)
	if err != nil {
		panic(err)
	}
	profile.Spec = spec
	profile.Digest = "sha256:" + strings.TrimPrefix(revision, "v1-")
	return &Profiles{
		byName:                 map[string]resolvedProfile{"go": profile},
		defaultRevision:        map[string]string{"go": revision},
		revisions:              map[string]map[string]resolvedProfile{"go": {revision: profile}},
		eligibility:            map[string]map[string]TemplatePolicy{"go": {revision: {}}},
		capacityLimit:          map[string]int{"go": 100},
		executorServiceAccount: "test-mecatl-execution-executor",
		executorTrust:          testExecutorTrust(),
		executorImage:          testExecutorImage,
		retention: map[string]map[string]WorkspaceRetention{
			"go": {revision: WorkspaceRetain},
		},
	}
}

const testExecutorImage = "registry.test/mecatl-executor@sha256:" +
	"bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"

func testExecutorTrust() ExecutorTrust {
	return ExecutorTrust{
		CASecret:        "provider-executor-ca",
		CAKey:           "ca.crt",
		ClientConfigMap: "test-mecatl-execution-executor-trust",
	}
}

func testPodInputs(profiles *Profiles, pod *corev1.Pod) executorPodInputs {
	inputs := executorPodInputs{
		pvc:            "workspace-test",
		serviceAccount: profiles.executorServiceAccount,
		trust:          profiles.executorTrust,
		executorImage:  profiles.executorImage,
		serverArgs:     testServerArgs(),
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == serverTLSVolume && volume.Secret != nil {
			inputs.tlsSecret = volume.Secret.SecretName
		}
	}
	return inputs
}
func testEnvironment() *unstructured.Unstructured {
	registry := testProfiles()
	revision := registry.defaultRevision["go"]
	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "execution.mecatl.dev/v1alpha1",
			"kind":       "ExecutionEnvironment",
			"metadata": map[string]any{
				"name":      "exec-test",
				"namespace": "ns",
				"uid":       string(types.UID("uid")),
			},
			"spec": map[string]any{
				"schemaVersion":    int64(3),
				"templateID":       "go",
				"templateRevision": revision,
				"templateDigest":   registry.byName["go"].Digest,
				"revision":         "rev",
				"desired":          "Active",
			},
			"status": map[string]any{
				"schemaVersion": int64(3),
				"epoch":         int64(1),
				"references":    []any{},
				"fenceState":    "Healthy",
			},
		},
	}
}
