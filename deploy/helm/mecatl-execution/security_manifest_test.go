package chart_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apiserver/pkg/admission"
	plugincel "k8s.io/apiserver/pkg/admission/plugin/cel"
	"k8s.io/apiserver/pkg/admission/plugin/policy/validating"
	"k8s.io/apiserver/pkg/cel/environment"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes/provider"
)

const (
	securityManifestConfigMap = "ConfigMap/test-mecatl-execution-security-manifest"
	securityManifestPolicy    = "ns-test-mecatl-execution-security-manifest"
	securityGenerationKey     = provider.SecurityGenerationAnnotation
)

func TestChartAnnotatesSecurityManifestWithoutProviderWrites(t *testing.T) {
	objects, err := renderLifetime(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := objects["ConfigMap/test-mecatl-execution-security-authority"]; ok {
		t.Fatal("chart still renders the security authority ConfigMap")
	}
	manifest := &unstructured.Unstructured{Object: objects[securityManifestConfigMap]}
	annotations := manifest.GetAnnotations()
	if annotations[securityGenerationKey] != "1" ||
		annotations["helm.sh/resource-policy"] != "keep" {
		t.Fatalf("security manifest annotations: %v", annotations)
	}
	deployment := objects["Deployment/test-mecatl-execution"]
	containers, _, _ := unstructured.NestedSlice(deployment,
		"spec", "template", "spec", "containers")
	args, _, _ := unstructured.NestedStringSlice(containers[0].(map[string]any), "args")
	want := "--security-manifest-configmap=test-mecatl-execution-security-manifest"
	if !slices.Contains(args, want) {
		t.Fatalf("provider args missing %q: %v", want, args)
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--security-authority") ||
			strings.HasPrefix(arg, "--security-policy-manifest") {
			t.Fatalf("provider still receives %q", arg)
		}
	}
	rules, _, _ := unstructured.NestedSlice(objects["Role/test-mecatl-execution"], "rules")
	found := false
	for _, r := range rules {
		rule := r.(map[string]any)
		names, _, _ := unstructured.NestedStringSlice(rule, "resourceNames")
		verbs, _, _ := unstructured.NestedStringSlice(rule, "verbs")
		if slices.Contains(names, "test-mecatl-execution-security-authority") {
			t.Fatalf("provider keeps RBAC on the authority ConfigMap: %v", rule)
		}
		if slices.Contains(names, "test-mecatl-execution-security-manifest") {
			found = true
			if len(names) != 1 || !slices.Equal(verbs, []string{"get", "list", "watch"}) {
				t.Fatalf("security manifest RBAC is not read-only: %v", rule)
			}
		}
	}
	if !found {
		t.Fatal("provider cannot read the security manifest")
	}
}

func TestChartRejectsInexactSecurityGeneration(t *testing.T) {
	base := `{"version":1,"generation":GEN,"tls":{"certificateFile":"tls.crt",` +
		`"privateKeyFile":"tls.key","clientCAFile":"clients.pem"},` +
		`"clients":[{"uri":"spiffe://mecatl.test/client/mecak8s","mayAttestOwner":true}]}`
	for _, generation := range []string{"1.5", "9007199254740992", `"2"`} {
		manifest := strings.Replace(base, "GEN", generation, 1)
		_, err := renderLifetime(t, nil, "--set-literal", "provider.securityManifest="+manifest)
		if err == nil {
			t.Fatalf("generation %s accepted", generation)
		}
	}
	manifest := strings.Replace(base, "GEN", "9007199254740991", 1)
	objects, err := renderLifetime(t, nil, "--set-literal", "provider.securityManifest="+manifest)
	if err != nil {
		t.Fatal(err)
	}
	got := (&unstructured.Unstructured{Object: objects[securityManifestConfigMap]}).GetAnnotations()
	if got[securityGenerationKey] != "9007199254740991" {
		t.Fatalf("largest exact generation annotation = %q", got[securityGenerationKey])
	}
}

func TestChartSecurityManifestPolicy(t *testing.T) {
	objects, err := renderLifetime(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	policy := objects["ValidatingAdmissionPolicy/"+securityManifestPolicy]
	policyAnnotations := (&unstructured.Unstructured{Object: policy}).GetAnnotations()
	if _, ok := policyAnnotations["helm.sh/resource-policy"]; ok {
		t.Fatal("security manifest policy must not be retained")
	}
	rules, _, _ := unstructured.NestedSlice(policy, "spec", "matchConstraints", "resourceRules")
	wantRules := []any{map[string]any{
		"apiGroups":     []any{""},
		"apiVersions":   []any{"v1"},
		"operations":    []any{"UPDATE"},
		"resources":     []any{"configmaps"},
		"resourceNames": []any{"test-mecatl-execution-security-manifest"},
	}}
	if !reflect.DeepEqual(rules, wantRules) {
		t.Fatalf("policy rules: %v", rules)
	}
	failure, _, _ := unstructured.NestedString(policy, "spec", "failurePolicy")
	if failure != "Fail" {
		t.Fatalf("policy failurePolicy = %q", failure)
	}
	binding := objects["ValidatingAdmissionPolicyBinding/"+securityManifestPolicy]
	actions, _, _ := unstructured.NestedStringSlice(binding, "spec", "validationActions")
	namespace, _, _ := unstructured.NestedString(binding,
		"spec", "matchResources", "namespaceSelector", "matchLabels", "kubernetes.io/metadata.name")
	policyName, _, _ := unstructured.NestedString(binding, "spec", "policyName")
	if !slices.Equal(actions, []string{"Deny"}) || namespace != "ns" ||
		policyName != securityManifestPolicy {
		t.Fatalf("policy binding: %v", binding)
	}

	var typed admissionv1.ValidatingAdmissionPolicy
	if err := runtime.DefaultUnstructuredConverter.FromUnstructured(policy, &typed); err != nil {
		t.Fatal(err)
	}
	validator := compilePolicy(t, &typed)
	data := map[string]any{"manifest.json": `{"generation":3}`}
	changed := map[string]any{"manifest.json": `{"generation":3,"clients":[]}`}
	binary := map[string]any{"x": "eA=="}
	for _, tc := range []struct {
		name       string
		old, next  string
		oldData    map[string]any
		nextData   map[string]any
		nextBinary map[string]any
		denied     string
	}{
		{"first upgrade from unannotated", "", "3", changed, data, nil, ""},
		{"same generation and content", "3", "3", data, data, nil, ""},
		{"same generation, changed content", "3", "3", data, changed, nil, "higher generation"},
		{"same generation, added binary data", "3", "3", data, data, binary, "higher generation"},
		{"same generation, removed data", "3", "3", data, nil, nil, "higher generation"},
		{"higher generation, changed content", "3", "4", data, changed, nil, ""},
		{"longer generation", "9", "10", data, changed, nil, ""},
		{"three digits", "99", "100", data, changed, nil, ""},
		{"nineteen digits", "3", "1000000000000000000", data, changed, nil, ""},
		{"lower generation", "3", "2", data, changed, nil, "must not decrease"},
		{"shorter generation", "10", "9", data, changed, nil, "must not decrease"},
		{"removed annotation", "3", "", data, changed, nil, "positive decimal"},
		{"malformed annotation", "3", "abc", data, data, nil, "positive decimal"},
		{"leading zero", "3", "03", data, data, nil, "positive decimal"},
		{"twenty digits", "3", "10000000000000000000", data, changed, nil, "positive decimal"},
		{"recover from malformed", "abc", "4", data, changed, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := configMapObject(tc.old, tc.oldData, nil)
			next := configMapObject(tc.next, tc.nextData, tc.nextBinary)
			denied := evaluatePolicy(t, validator, old, next)
			if tc.denied == "" && denied != "" || !strings.Contains(denied, tc.denied) {
				t.Fatalf("denial = %q, want %q", denied, tc.denied)
			}
		})
	}
}

func configMapObject(generation string, data, binary map[string]any) *unstructured.Unstructured {
	metadata := map[string]any{"name": "test-mecatl-execution-security-manifest", "namespace": "ns"}
	if generation != "" {
		metadata["annotations"] = map[string]any{securityGenerationKey: generation}
	}
	object := map[string]any{"apiVersion": "v1", "kind": "ConfigMap", "metadata": metadata}
	if data != nil {
		object["data"] = data
	}
	if binary != nil {
		object["binaryData"] = binary
	}
	return &unstructured.Unstructured{Object: object}
}

func compilePolicy(
	t *testing.T,
	policy *admissionv1.ValidatingAdmissionPolicy,
) validating.Validator {
	t.Helper()
	compiler, err := plugincel.NewCompositedCompiler(
		environment.MustBaseEnvSet(environment.DefaultCompatibilityVersion()),
	)
	if err != nil {
		t.Fatal(err)
	}
	vars := plugincel.OptionalVariableDeclarations{HasAuthorizer: true}
	var variables []plugincel.NamedExpressionAccessor
	for _, v := range policy.Spec.Variables {
		variables = append(variables, &validating.Variable{Name: v.Name, Expression: v.Expression})
	}
	compiler.CompileAndStoreVariables(variables, vars, environment.StoredExpressions)
	var validations []plugincel.ExpressionAccessor
	for _, v := range policy.Spec.Validations {
		validations = append(validations,
			&validating.ValidationCondition{Expression: v.Expression, Message: v.Message})
	}
	return validating.NewValidator(
		compiler.CompileCondition(validations, vars, environment.StoredExpressions),
		nil,
		compiler.CompileCondition(nil, vars, environment.StoredExpressions),
		compiler.CompileCondition(nil, vars, environment.StoredExpressions),
		policy.Spec.FailurePolicy,
		nil,
	)
}

func evaluatePolicy(
	t *testing.T,
	validator validating.Validator,
	old *unstructured.Unstructured,
	next *unstructured.Unstructured,
) string {
	t.Helper()
	gvk := corev1.SchemeGroupVersion.WithKind("ConfigMap")
	gvr := corev1.SchemeGroupVersion.WithResource("configmaps")
	attributes := admission.NewAttributesRecord(
		next,
		old,
		gvk,
		"ns",
		next.GetName(),
		gvr,
		"",
		admission.Update,
		&metav1.UpdateOptions{},
		false,
		nil,
	)
	versioned := &admission.VersionedAttributes{
		Attributes:         attributes,
		VersionedKind:      gvk,
		VersionedObject:    admission.NewLazyObject(next),
		VersionedOldObject: admission.NewLazyObject(old),
	}
	result := validator.Validate(t.Context(), gvr, versioned, nil, nil, 1_000_000, nil)
	var denied []string
	for _, decision := range result.Decisions {
		if decision.Evaluation == validating.EvalError {
			t.Fatalf("policy evaluation error: %s", decision.Message)
		}
		if decision.Action == validating.ActionDeny {
			denied = append(denied, decision.Message)
		}
	}
	return strings.Join(denied, "; ")
}
