package provider

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/validation"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/stacklok/mecatl/internal/buildinfo"
)

func reconciledExecutorPod(
	t *testing.T,
	profiles *Profiles,
	env *unstructured.Unstructured,
) *corev1.Pod {
	t.Helper()
	k := kubefake.NewSimpleClientset()
	d := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), env)
	r := NewReconciler(d, k, "ns", profiles)
	for range 2 {
		if err := r.Reconcile(t.Context(), env.GetName()); err != nil {
			t.Fatal(err)
		}
	}
	pod, err := k.CoreV1().Pods("ns").Get(t.Context(), "executor-test", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	return pod
}

func TestExecutorPodMountsTheExecutorImage(t *testing.T) {
	pod := reconciledExecutorPod(t, testProfiles(), testEnvironment())
	wantVolume := corev1.Volume{Name: "mecatl", VolumeSource: corev1.VolumeSource{
		Image: &corev1.ImageVolumeSource{
			Reference:  testExecutorImage,
			PullPolicy: corev1.PullIfNotPresent,
		},
	}}
	if len(pod.Spec.Volumes) != 5 || !reflect.DeepEqual(pod.Spec.Volumes[4], wantVolume) {
		t.Fatalf("executor image volume = %+v", pod.Spec.Volumes)
	}
	c := pod.Spec.Containers[0]
	wantMount := corev1.VolumeMount{Name: "mecatl", MountPath: "/.mecatl", ReadOnly: true}
	if !slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool {
		return reflect.DeepEqual(m, wantMount)
	}) {
		t.Fatalf("executor image mount = %+v", c.VolumeMounts)
	}
	wantEnv := []corev1.EnvVar{
		{Name: "HOME", Value: "/workspace"},
		{Name: "TMPDIR", Value: "/tmp"},
		{Name: "USER", Value: "nonroot"},
		{Name: "LOGNAME", Value: "nonroot"},
	}
	if !reflect.DeepEqual(c.Env, wantEnv) || len(c.EnvFrom) != 0 {
		t.Fatalf("executor env = %+v, envFrom = %+v", c.Env, c.EnvFrom)
	}
	if !reflect.DeepEqual(c.Command, []string{"/.mecatl/mecatl-executor", "serve"}) {
		t.Fatalf("executor command = %q", c.Command)
	}
	version := pod.Labels["execution.mecatl.dev/provider-version"]
	if version == "" || version != providerVersionLabelValue(buildinfo.BuildID) {
		t.Fatalf("provider version label = %q, build %q", version, buildinfo.BuildID)
	}
}

func TestExecutorDriftCheckCoversTheExecutorImage(t *testing.T) {
	env := testEnvironment()
	profiles := testProfiles()
	pod := reconciledExecutorPod(t, profiles, env)
	pod.UID = "pod-uid"
	_ = unstructured.SetNestedField(env.Object, "pod-uid", "status", "pod", "uid")
	profile, _ := profiles.get("go")
	inputs := testPodInputs(profiles, pod)
	mount := slices.IndexFunc(pod.Spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == "mecatl"
	})
	for name, mutate := range map[string]func(*corev1.Pod){
		"no version label": func(p *corev1.Pod) {
			delete(p.Labels, "execution.mecatl.dev/provider-version")
		},
		"other version label": func(p *corev1.Pod) {
			p.Labels["execution.mecatl.dev/provider-version"] = "v0.0.1"
		},
		"injected env": func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.Env = append(c.Env, corev1.EnvVar{Name: "AWS_REGION", Value: "us-east-1"})
		},
	} {
		changed := pod.DeepCopy()
		mutate(changed)
		if err := validatePod(env, profile, inputs, changed); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	release := map[string]func(*corev1.Pod){
		"other executor image": func(p *corev1.Pod) {
			p.Spec.Volumes[4].Image.Reference = strings.Replace(testExecutorImage, "b", "c", 1)
		},
		"pull policy": func(p *corev1.Pod) {
			p.Spec.Volumes[4].Image.PullPolicy = corev1.PullAlways
		},
		"writable mount": func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts[mount].ReadOnly = false
		},
		"moved mount": func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts[mount].MountPath = "/mecatl"
		},
		"duplicated env": func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.Env = append(c.Env, c.Env[0])
		},
		"missing env": func(p *corev1.Pod) {
			p.Spec.Containers[0].Env = p.Spec.Containers[0].Env[1:]
		},
		"changed env": func(p *corev1.Pod) {
			p.Spec.Containers[0].Env[0].Value = "/root"
		},
		"no env": func(p *corev1.Pod) {
			p.Spec.Containers[0].Env = nil
		},
		"executor from the environment image": func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.Command = []string{"/mecatl-executor", "serve"}
		},
		"Pod from before the executor image": func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.Command = []string{"/mecatl-executor", "serve"}
			c.Env = nil
			c.VolumeMounts = slices.Delete(c.VolumeMounts, mount, mount+1)
			p.Spec.Volumes = p.Spec.Volumes[:4]
			delete(p.Labels, "execution.mecatl.dev/provider-version")
		},
	}
	other := map[string]func(*corev1.Pod){
		"renamed volume": func(p *corev1.Pod) {
			p.Spec.Volumes[4].Name = "executor"
		},
		"other volume source": func(p *corev1.Pod) {
			p.Spec.Volumes[4].VolumeSource = corev1.VolumeSource{
				EmptyDir: &corev1.EmptyDirVolumeSource{},
			}
		},
		"sixth volume": func(p *corev1.Pod) {
			p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{
				Name:         "extra",
				VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
			})
		},
		"env from Secret": func(p *corev1.Pod) {
			p.Spec.Containers[0].Env[2].Value = ""
			p.Spec.Containers[0].Env[2].ValueFrom = &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{Key: "user"},
			}
		},
		"injected env from Secret": func(p *corev1.Pod) {
			c := &p.Spec.Containers[0]
			c.Env = append(c.Env, corev1.EnvVar{
				Name:      "TOKEN",
				ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{Key: "t"}},
			})
		},
		"envFrom": func(p *corev1.Pod) {
			p.Spec.Containers[0].EnvFrom = []corev1.EnvFromSource{{
				ConfigMapRef: &corev1.ConfigMapEnvSource{},
			}}
		},
		"environment image": func(p *corev1.Pod) {
			p.Spec.Containers[0].Image = "example@sha256:" + strings.Repeat("c", 64)
		},
		"security context": func(p *corev1.Pod) {
			p.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem = new(false)
		},
		"workspace mount": func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts[0].MountPath = "/home"
		},
		"pre-executor-image Pod on another node selector": func(p *corev1.Pod) {
			p.Spec.Volumes = p.Spec.Volumes[:4]
			p.Spec.NodeSelector = map[string]string{"pool": "other"}
		},
	}
	for name, mutate := range map[string]func(*corev1.Pod){
		"environment image": other["environment image"],
		"Pod security context": func(p *corev1.Pod) {
			p.Spec.SecurityContext.RunAsNonRoot = new(false)
		},
	} {
		other["outdated with another "+name] = func(p *corev1.Pod) {
			release["Pod from before the executor image"](p)
			mutate(p)
		}
	}
	requireDrift(t, env, profile, inputs, pod, release, true)
	requireDrift(t, env, profile, inputs, pod, other, false)
	unrecorded := env.DeepCopy()
	unstructured.RemoveNestedField(unrecorded.Object, "status", "pod")
	requireDrift(t, unrecorded, profile, inputs, pod, release, false)
}

func TestTemplatesWithDifferentImagesShareTheExecutorImage(t *testing.T) {
	first := testProfiles()
	second := testProfiles()
	profile := second.byName["go"]
	profile.Spec.Image = "example@sha256:" + strings.Repeat("c", 64)
	revision, err := CanonicalTemplateRevision(profile.Spec)
	if err != nil {
		t.Fatal(err)
	}
	profile.Digest = "sha256:" + strings.TrimPrefix(revision, "v1-")
	second.byName["go"] = profile
	second.defaultRevision["go"] = revision
	second.revisions["go"] = map[string]resolvedProfile{revision: profile}
	second.eligibility["go"] = map[string]TemplatePolicy{revision: {}}
	second.retention["go"] = map[string]WorkspaceRetention{revision: WorkspaceRetain}
	secondEnv := testEnvironment()
	spec := secondEnv.Object["spec"].(map[string]any)
	spec["templateRevision"], spec["templateDigest"] = revision, profile.Digest

	a := reconciledExecutorPod(t, first, testEnvironment())
	b := reconciledExecutorPod(t, second, secondEnv)
	if a.Spec.Containers[0].Image == b.Spec.Containers[0].Image {
		t.Fatal("templates share an environment image")
	}
	if !reflect.DeepEqual(a.Spec.Volumes[4], b.Spec.Volumes[4]) ||
		a.Spec.Volumes[4].Image.Reference != testExecutorImage {
		t.Fatalf("executor images differ: %+v, %+v", a.Spec.Volumes[4], b.Spec.Volumes[4])
	}
}

func TestProviderVersionLabelValue(t *testing.T) {
	long := "v1.2.3-" + strings.Repeat("a", 70)
	for buildID, want := range map[string]string{
		"v1.2.3":                  "v1.2.3",
		"v1.2.3-rc.1":             "v1.2.3-rc.1",
		"v0.9.0-4-gabcdef1-dirty": "v0.9.0-4-gabcdef1-dirty",
		"dev":                     "dev",
		"dev+0123456789ab":        "dev_0123456789ab",
		"dev+0123456789ab.dirty":  "dev_0123456789ab.dirty",
		long:                      long[:63],
		"+dev+":                   "dev",
	} {
		got := providerVersionLabelValue(buildID)
		if got != want || len(validation.IsValidLabelValue(got)) != 0 {
			t.Errorf("providerVersionLabelValue(%q) = %q, want %q", buildID, got, want)
		}
	}
}
