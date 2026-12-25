package provider

import (
	"os"
	"strings"
	"testing"

	apiextensions "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apiextensionsvalidation "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/validation"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/cel"
	"k8s.io/apiextensions-apiserver/pkg/apiserver/schema/pruning"
	apiservervalidation "k8s.io/apiextensions-apiserver/pkg/apiserver/validation"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/yaml"
)

func loadExecutionEnvironmentCRD(t *testing.T) (*apiextensionsv1.CustomResourceDefinition, *apiextensions.CustomResourceDefinition) {
	t.Helper()
	raw, err := os.ReadFile("../../../../deploy/helm/mecatl-execution/crds/executionenvironment.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var crd apiextensionsv1.CustomResourceDefinition
	if err := yaml.Unmarshal(raw, &crd); err != nil {
		t.Fatal(err)
	}
	apiextensionsv1.SetDefaults_CustomResourceDefinition(&crd)
	var internal apiextensions.CustomResourceDefinition
	if err := apiextensionsv1.Convert_v1_CustomResourceDefinition_To_apiextensions_CustomResourceDefinition(&crd, &internal, nil); err != nil {
		t.Fatal(err)
	}
	return &crd, &internal
}

func TestExecutionEnvironmentCRDIsAcceptedByKubernetesValidation(t *testing.T) {
	_, internal := loadExecutionEnvironmentCRD(t)
	if errs := apiextensionsvalidation.ValidateCustomResourceDefinition(t.Context(), internal); len(errs) != 0 {
		t.Fatalf("CRD is not installable: %v", errs.ToAggregate())
	}
}

func TestExecutionEnvironmentSchemaAdmission(t *testing.T) {
	crd, _ := loadExecutionEnvironmentCRD(t)
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	validator, _, err := apiservervalidation.NewSchemaValidator(&internal)
	if err != nil {
		t.Fatal(err)
	}
	validObject := func() map[string]any {
		return map[string]any{
			"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "env"},
			"spec":   map[string]any{"schemaVersion": currentSchemaVersion, "allocationID": "allocation", "revision": "revision", "ownerHash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "clientHash": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "bindingID": "binding", "requestFingerprint": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "templateID": "go", "templateRevision": "v1-dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "templateDigest": "sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd", "image": "@sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee", "storageClass": "standard", "storageSize": "1Gi", "resources": map[string]any{"cpuRequest": "1", "memoryRequest": "1Mi", "cpuLimit": "1", "memoryLimit": "1Mi"}, "desired": "Active"},
			"status": map[string]any{"schemaVersion": currentSchemaVersion},
		}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
		valid  bool
	}{
		{"current", func(map[string]any) {}, true},
		{"omitted-spec", func(o map[string]any) { delete(o["spec"].(map[string]any), "schemaVersion") }, false},
		{
			"old-spec",
			func(o map[string]any) { o["spec"].(map[string]any)["schemaVersion"] = int64(2) },
			false,
		},
		{
			"unknown-spec",
			func(o map[string]any) { o["spec"].(map[string]any)["schemaVersion"] = int64(4) },
			false,
		},
		{
			"malformed-spec",
			func(o map[string]any) { o["spec"].(map[string]any)["schemaVersion"] = "3" },
			false,
		},
		{"status-not-initialized", func(o map[string]any) { delete(o, "status") }, true},
		{"admitted-capabilities", func(o map[string]any) {
			admitted := []any{"filesystem", "foreground-command"}
			o["spec"].(map[string]any)["admittedCapabilities"] = admitted
		}, true},
		{"unknown-admitted-capability", func(o map[string]any) {
			o["spec"].(map[string]any)["admittedCapabilities"] = []any{"filesystem", "shell"}
		}, false},
		{"recipe", func(o map[string]any) {
			spec, seconds := testProfiles().current().byName["go"].Spec, int64(5)
			scheduled(&spec, &seconds)
			recipe, _ := recipeObject(spec)
			o["spec"].(map[string]any)[recipeField] = recipe
			o["spec"].(map[string]any)[revokedField] = true
		}, true},
		{"recipe-missing-field", func(o map[string]any) {
			recipe, _ := recipeObject(testProfiles().current().byName["go"].Spec)
			delete(recipe, "image")
			o["spec"].(map[string]any)[recipeField] = recipe
		}, false},
		{"empty-admitted-capabilities", func(o map[string]any) {
			o["spec"].(map[string]any)["admittedCapabilities"] = []any{}
		}, false},
		{
			"old-status",
			func(o map[string]any) { o["status"].(map[string]any)["schemaVersion"] = int64(2) },
			false,
		},
		{
			"unknown-status",
			func(o map[string]any) { o["status"].(map[string]any)["schemaVersion"] = int64(4) },
			false,
		},
		{
			"malformed-status",
			func(o map[string]any) { o["status"].(map[string]any)["schemaVersion"] = "3" },
			false,
		},
		{"legacy-operation-lease", func(o map[string]any) {
			o["status"].(map[string]any)["activeOperation"] = legacyOperationLease()
		}, true},
		{"replacement-request", func(o map[string]any) {
			o["status"].(map[string]any)[replacementRequest] = replacementRequestStatus()
		}, true},
		{"replacement-request-without-pod", func(o map[string]any) {
			request := replacementRequestStatus()
			request["podUID"] = ""
			o["status"].(map[string]any)[replacementRequest] = request
		}, false},
		{"server-certificate-pin", func(o map[string]any) {
			o["status"].(map[string]any)["serverCertificate"] = serverCertificateStatus("pod-uid")
		}, true},
		{"server-certificate-before-pod", func(o map[string]any) {
			o["status"].(map[string]any)["serverCertificate"] = serverCertificateStatus("")
		}, true},
		{"server-certificate-bad-fingerprint", func(o map[string]any) {
			pin := serverCertificateStatus("pod-uid")
			pin["fingerprint"] = "AB"
			o["status"].(map[string]any)["serverCertificate"] = pin
		}, false},
		{"server-certificate-without-secret", func(o map[string]any) {
			pin := serverCertificateStatus("pod-uid")
			delete(pin, "secretName")
			o["status"].(map[string]any)["serverCertificate"] = pin
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			object := validObject()
			tc.mutate(object)
			errs := apiservervalidation.ValidateCustomResource(nil, object, validator)
			if (len(errs) == 0) != tc.valid {
				t.Fatalf("valid=%t errors=%v", tc.valid, errs)
			}
		})
	}
}

func TestExecutionEnvironmentCRDPreservesControllerStatus(t *testing.T) {
	crd, _ := loadExecutionEnvironmentCRD(t)
	var internal apiextensions.JSONSchemaProps
	if err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(crd.Spec.Versions[0].Schema.OpenAPIV3Schema, &internal, nil); err != nil {
		t.Fatal(err)
	}
	structural, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	obj := map[string]any{"apiVersion": "execution.mecatl.dev/v1alpha1", "kind": "ExecutionEnvironment", "metadata": map[string]any{"name": "env"}, "spec": map[string]any{}, "status": map[string]any{
		"schemaVersion":      int64(3),
		"observedGeneration": int64(9),
		"epoch":              int64(3),
		"grantGeneration":    int64(4),
		"fenceState":         "Healthy",

		"references": []any{map[string]any{"bindingID": "binding", "state": "Published", "operationID": "op", "sourceBindingID": "source", "createdAt": "2026-09-17T00:00:00Z"}},
		"pvc":        map[string]any{"name": "pvc", "uid": "pvc-uid"}, "pod": map[string]any{"name": "pod", "uid": "pod-uid"},
		"activeRun":          map[string]any{"bindingID": "binding", "runID": "run", "claimID": "claim", "operationID": "acquire", "ownerHash": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "clientHash": "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "epoch": int64(3), "grantGeneration": int64(4), "expiresAt": "2026-09-17T00:01:00Z"},
		"renewReceipts":      []any{map[string]any{"operationID": "renew", "fingerprint": "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc", "expiresAt": "2026-09-17T00:01:00Z"}},
		"lifecycleOperation": map[string]any{"id": "life", "type": "ReplaceExecutor", "phase": "Quiescing", "expectedEpoch": int64(3), "expectedPodUID": "pod-uid", "expectedPVCUID": "pvc-uid", "createdAt": "2026-09-17T00:00:00Z"},
		"terminationProof":   map[string]any{"operationID": "life", "podUID": "pod-uid", "pvcUID": "pvc-uid", "epoch": int64(3), "podPhase": "Failed", "observedAt": "2026-09-17T00:00:00Z"},
		"serverCertificate":  serverCertificateStatus("pod-uid"),
		"replacementRequest": replacementRequestStatus(),
		"conditions":         []any{map[string]any{"type": "Ready", "status": "True", "reason": "Reconciled", "message": "ready", "observedGeneration": int64(9), "lastTransitionTime": "2026-09-17T00:00:00Z"}},
	}}
	obj["spec"].(map[string]any)["admittedCapabilities"] = []any{"filesystem", "foreground-command"}
	pruning.Prune(obj, structural, true)
	for _, path := range [][]string{
		{"spec", "admittedCapabilities"},
		{"status", "schemaVersion"},
		{"status", "observedGeneration"},
		{"status", "epoch"},
		{"status", "grantGeneration"},
		{"status", "references"},
		{"status", "pvc"},
		{"status", "pod"},
		{"status", "activeRun", "grantGeneration"},
		{"status", "renewReceipts"},
		{"status", "lifecycleOperation"},
		{"status", "terminationProof"},
		{"status", "serverCertificate", "podUID"},
		{"status", replacementRequest, "podUID"},
		{"status", "conditions"},
	} {
		if _, found, err := unstructured.NestedFieldNoCopy(obj, path...); err != nil || !found {
			t.Fatalf("CRD pruning removed controller field %v (found=%t err=%v)", path, found, err)
		}
	}
}

func replacementRequestStatus() map[string]any {
	return map[string]any{"podUID": "pod-uid", "requestedAt": "2026-09-17T00:00:00Z"}
}

func legacyOperationLease() map[string]any {
	return map[string]any{
		"id": "file", "operation": "file.read", "startedAt": "2026-09-17T00:00:00Z",
		"claimID": "claim", "runID": "run", "epoch": int64(3), "holderID": "holder",
		"renewedAt": "2026-09-17T00:00:01Z", "expiresAt": "2026-09-17T00:01:00Z",
	}
}

func TestExecutionEnvironmentCRDPrunesLegacyOperationLease(t *testing.T) {
	crd, _ := loadExecutionEnvironmentCRD(t)
	var internal apiextensions.JSONSchemaProps
	err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema,
		&internal,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	structural, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	obj := map[string]any{"status": map[string]any{
		"fenceState":      "Healthy",
		"activeOperation": legacyOperationLease(),
	}}
	pruning.Prune(obj, structural, true)
	if _, found, _ := unstructured.NestedFieldNoCopy(obj, "status", "activeOperation"); found {
		t.Fatal("CRD kept the removed operation lease")
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(obj, "status", "fenceState"); !found {
		t.Fatal("pruning the lease removed other status")
	}
}

func serverCertificateStatus(podUID string) map[string]any {
	pin := map[string]any{
		"secretName":  "executor-tls-test-0123456789abcdef",
		"fingerprint": strings.Repeat("ab", 32),
	}
	if podUID != "" {
		pin["podUID"] = podUID
	}
	return pin
}

func TestExecutionEnvironmentAdmittedCapabilitiesAreImmutable(t *testing.T) {
	crd, _ := loadExecutionEnvironmentCRD(t)
	var internal apiextensions.JSONSchemaProps
	err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema,
		&internal,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	structural, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	validator := cel.NewValidator(structural, true, 1_000_000)
	object := func(admitted ...any) map[string]any {
		spec := map[string]any{"desired": "Active"}
		if admitted != nil {
			spec["admittedCapabilities"] = admitted
		}
		return map[string]any{"spec": spec}
	}
	both := []any{"filesystem", "foreground-command"}
	cases := []struct {
		name          string
		before, after map[string]any
		valid         bool
	}{
		{"unchanged", object(both...), object("foreground-command", "filesystem"), true},
		{"absent stays absent", object(), object(), true},
		{"narrowed", object(both...), object("filesystem"), false},
		{"removed", object(both...), object(), false},
		{"added later", object(), object(both...), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			errs, _ := validator.Validate(
				t.Context(),
				field.NewPath("root"),
				structural,
				tc.after,
				tc.before,
				10_000_000,
			)
			if (len(errs) == 0) != tc.valid {
				t.Fatalf("valid=%t errors=%v", tc.valid, errs)
			}
		})
	}
}

func TestExecutionEnvironmentRecipeAndRevocationTransitions(t *testing.T) {
	crd, _ := loadExecutionEnvironmentCRD(t)
	var internal apiextensions.JSONSchemaProps
	err := apiextensionsv1.Convert_v1_JSONSchemaProps_To_apiextensions_JSONSchemaProps(
		crd.Spec.Versions[0].Schema.OpenAPIV3Schema,
		&internal,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	structural, err := schema.NewStructural(&internal)
	if err != nil {
		t.Fatal(err)
	}
	validator := cel.NewValidator(structural, true, 1_000_000)
	recipe, err := recipeObject(testProfiles().current().byName["go"].Spec)
	if err != nil {
		t.Fatal(err)
	}
	changed, _ := recipeObject(testProfiles().current().byName["go"].Spec)
	changed["storageSize"] = "2Gi"
	object := func(recipe map[string]any, revoked any) map[string]any {
		spec := map[string]any{"desired": "Active"}
		if recipe != nil {
			spec[recipeField] = recipe
		}
		if revoked != nil {
			spec[revokedField] = revoked
		}
		return map[string]any{"spec": spec}
	}
	for _, tc := range []struct {
		name          string
		before, after map[string]any
		valid         bool
	}{
		{"recipe recorded once", object(nil, nil), object(recipe, nil), true},
		{"recipe unchanged", object(recipe, nil), object(recipe, nil), true},
		{"recipe changed", object(recipe, nil), object(changed, nil), false},
		{"recipe removed", object(recipe, nil), object(nil, nil), false},
		{"revoked", object(nil, false), object(nil, true), true},
		{"revoked from absent", object(nil, nil), object(nil, true), true},
		{"unrevoked", object(nil, true), object(nil, false), false},
		{"revocation removed", object(nil, true), object(nil, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs, _ := validator.Validate(
				t.Context(),
				field.NewPath("root"),
				structural,
				tc.after,
				tc.before,
				10_000_000,
			)
			if (len(errs) == 0) != tc.valid {
				t.Fatalf("valid=%t errors=%v", tc.valid, errs)
			}
		})
	}
	pruned := object(recipe, true)
	pruning.Prune(pruned, structural, true)
	if got, _, _ := unstructured.NestedMap(pruned, "spec", recipeField); len(got) != len(recipe) {
		t.Fatalf("CRD pruning dropped recipe fields: %v", got)
	}
}
