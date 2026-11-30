package mecak8s_test

import (
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"sigs.k8s.io/yaml"

	mcpadapter "github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/cliconfig"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
)

func chartDir(t *testing.T) string {
	t.Helper()
	return "."
}

func TestExecutionTemplateClientChartRequiresOwnerGrants(t *testing.T) {
	base := []string{"template", "qualification", ".", "-f", "../../mecatl-execution-kind/mecak8s-values.yaml", "--set-string", "execution.templateRevision=v1-" + strings.Repeat("a", 64)}
	rendered, err := helm(t, base...)
	if err != nil {
		t.Fatal(err)
	}
	args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
	for _, expected := range []string{"--execution-template-id=go", "--execution-template-revision=v1-" + strings.Repeat("a", 64), "--execution-allowed-subjects=alice"} {
		if !slices.Contains(args, expected) {
			t.Fatalf("client chart omitted %q", expected)
		}
	}
	for _, invalid := range [][]string{{"--set-json", "execution.allowedSubjects=[]"}, {"--set", "execution.profile=go"}, {"--set-json", `execution.allowedSubjects=["alice,anyone"]`}} {
		if output, err := helm(t, append(append([]string{}, base...), invalid...)...); err == nil {
			t.Fatalf("unsafe execution client values rendered: %s", output)
		}
	}
}

func TestExecutionAllowedPrincipalsChart(t *testing.T) {
	base := []string{"template", "qualification", ".", "-f", "../../mecatl-execution-kind/mecak8s-values.yaml", "--set-string", "execution.templateRevision=v1-" + strings.Repeat("a", 64), "--set-json", "execution.allowedSubjects=[]"}
	subID := []string{"--set", "oidc.ownerIdentity=sub_id", "--set", "oidc.acceptedClientIDs={mecatui}"}
	principals := []string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example","subject":"alice"},{"issuer":"https://idp.example","subject":"auth0|bob"},{"issuer":"http://127.0.0.1:5556/dex","subject":"team carol"},{"issuer":"https://idp.example/tenant%2Fa","subject":"dave"}]`}
	for name, extra := range map[string][]string{"owner identity off": nil, "owner identity sub_id": subID} {
		t.Run(name, func(t *testing.T) {
			rendered, err := helm(t, slices.Concat(base, principals, extra)...)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, rendered)
			}
			args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
			for _, expected := range []string{"--execution-allowed-principal=https://idp.example|alice", "--execution-allowed-principal=https://idp.example|auth0|bob", "--execution-allowed-principal=http://127.0.0.1:5556/dex|team carol", "--execution-allowed-principal=https://idp.example/tenant%2Fa|dave"} {
				if !slices.Contains(args, expected) {
					t.Fatalf("args %q omit %q", args, expected)
				}
			}
			if slices.ContainsFunc(args, func(arg string) bool { return strings.HasPrefix(arg, "--execution-allowed-subjects") }) {
				t.Fatalf("args %q carry an empty subject allowlist", args)
			}
		})
	}
	for name, tc := range map[string]struct {
		extra []string
		want  string
	}{
		"subjects with owner identity sub_id": {slices.Concat([]string{"--set-json", "execution.allowedSubjects=[\"alice\"]"}, subID), "use execution.allowedPrincipals"},
		"both forms":                          {slices.Concat([]string{"--set-json", "execution.allowedSubjects=[\"alice\"]"}, principals), "mutually exclusive"},
		"neither form":                        {nil, "allowedPrincipals"},
		"missing issuer":                      {[]string{"--set-json", `execution.allowedPrincipals=[{"subject":"alice"}]`}, "issuer"},
		"empty subject":                       {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example","subject":""}]`}, "subject"},
		"separator in issuer":                 {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example|x","subject":"alice"}]`}, "issuer"},
		"padded subject":                      {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example","subject":" alice"}]`}, "subject"},
		"trailing space in subject":           {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example","subject":"alice "}]`}, "subject"},
		"issuer without scheme":               {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"idp.example","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with other scheme":            {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"ftp://idp.example","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer without host":                 {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https:///tenant","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with credentials":             {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://user@idp.example","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with query":                   {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example?x=1","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with fragment":                {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example#x","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with malformed escape":        {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example/%zz","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with truncated escape":        {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example/%4","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with brace in host":           {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp{x}.example","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"issuer with backslash in host":       {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp\\x.example","subject":"alice"}]`}, "must be an https:// or http:// URL"},
		"duplicate":                           {[]string{"--set-json", `execution.allowedPrincipals=[{"issuer":"https://idp.example","subject":"alice"},{"issuer":"https://idp.example","subject":"alice"}]`}, "allowedPrincipals"},
	} {
		t.Run(name, func(t *testing.T) {
			output, err := helm(t, slices.Concat(base, tc.extra)...)
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("render = %v, want failure mentioning %q:\n%s", err, tc.want, output)
			}
		})
	}
}

func TestMecak8sHelmChart_ReleaseMetadataMatchesVersion(t *testing.T) {
	versionData, err := os.ReadFile("../../../VERSION")
	if err != nil {
		t.Fatalf("read root VERSION: %v", err)
	}
	version := strings.TrimSpace(string(versionData))

	chartData, err := os.ReadFile("Chart.yaml")
	if err != nil {
		t.Fatalf("read Chart.yaml: %v", err)
	}
	var chart struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(chartData, &chart); err != nil {
		t.Fatalf("parse Chart.yaml: %v", err)
	}

	valuesData, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatalf("read values.yaml: %v", err)
	}
	var values struct {
		Image struct {
			Tag string `yaml:"tag"`
		} `yaml:"image"`
	}
	if err := yaml.Unmarshal(valuesData, &values); err != nil {
		t.Fatalf("parse values.yaml: %v", err)
	}

	if chart.Version != version || chart.AppVersion != "v"+version || values.Image.Tag != "v"+version {
		t.Fatalf("release metadata is not synchronized: VERSION=%q chart.version=%q chart.appVersion=%q image.tag=%q",
			version, chart.Version, chart.AppVersion, values.Image.Tag)
	}
}

// The Studio chart has no Go package of its own; release PRs bump it with this
// chart, so its drift check lives beside this one.
func TestMecatlStudioHelmChart_ReleaseMetadataMatchesVersion(t *testing.T) {
	versionData, err := os.ReadFile("../../../VERSION")
	if err != nil {
		t.Fatalf("read root VERSION: %v", err)
	}
	version := strings.TrimSpace(string(versionData))

	chartData, err := os.ReadFile("../mecatl-studio/Chart.yaml")
	if err != nil {
		t.Fatalf("read mecatl-studio Chart.yaml: %v", err)
	}
	var chart struct {
		Version    string `yaml:"version"`
		AppVersion string `yaml:"appVersion"`
	}
	if err := yaml.Unmarshal(chartData, &chart); err != nil {
		t.Fatalf("parse mecatl-studio Chart.yaml: %v", err)
	}

	if chart.Version != version || chart.AppVersion != "v"+version {
		t.Fatalf("mecatl-studio release metadata is not synchronized: VERSION=%q chart.version=%q chart.appVersion=%q",
			version, chart.Version, chart.AppVersion)
	}
}

func helm(t *testing.T, args ...string) (string, error) {
	t.Helper()
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required for chart render tests")
	}
	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(kubeconfig, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("helm", args...)
	cmd.Dir = chartDir(t)
	cmd.Env = append(os.Environ(), "KUBECONFIG="+kubeconfig, "HELM_NAMESPACE=", "HELM_KUBECONTEXT=")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func serviceFromRender(t *testing.T, rendered string) *corev1.Service {
	t.Helper()
	for _, document := range strings.Split(rendered, "\n---") {
		var meta struct {
			Kind string `yaml:"kind"`
		}
		if err := yaml.Unmarshal([]byte(document), &meta); err != nil || meta.Kind != "Service" {
			continue
		}
		var service corev1.Service
		if err := yaml.Unmarshal([]byte(document), &service); err != nil {
			t.Fatal(err)
		}
		// The Keycloak fixture renders a Redis Service too; select the
		// chart's own Service by name rather than document order.
		if !strings.HasSuffix(service.Name, "-mecak8s") {
			continue
		}
		return &service
	}
	t.Fatal("rendered chart has no mecak8s Service")
	return nil
}

func assertFixtureServiceNodePorts(t *testing.T, rendered string) {
	t.Helper()
	service := serviceFromRender(t, rendered)
	if service.Spec.Type != corev1.ServiceTypeNodePort {
		t.Fatalf("Service type = %q, want NodePort", service.Spec.Type)
	}
	got := map[string]int32{}
	for _, port := range service.Spec.Ports {
		got[port.Name] = port.NodePort
	}
	want := map[string]int32{"grpc": 30080, "http": 30081}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Service NodePorts = %#v, want %#v", got, want)
	}
}

func deploymentFromRender(t *testing.T, rendered string) *appsv1.Deployment {
	t.Helper()
	for _, document := range strings.Split(rendered, "\n---") {
		var meta struct {
			Kind string `yaml:"kind"`
		}
		if err := yaml.Unmarshal([]byte(document), &meta); err != nil || meta.Kind != "Deployment" {
			continue
		}
		var deployment appsv1.Deployment
		if err := yaml.Unmarshal([]byte(document), &deployment); err != nil {
			t.Fatal(err)
		}
		return &deployment
	}
	t.Fatal("rendered chart has no Deployment")
	return nil
}

// installIDEnvVar is the chart-provisioned product-metrics install id
// (install-id-configmap.yaml). It is UNCONDITIONAL — mecak8s is storage-free,
// so the local-file mechanism the other binaries use would mint a
// fresh id on every pod restart — which means every env-shape assertion below
// is about the OTHER, opt-in variables. appEnv drops it so those assertions
// keep saying exactly what they said before it existed.
const installIDEnvVar = "MECATL_PRODUCT_METRICS_INSTALL_ID"

// installationIDEnvVar is the OPERATOR-facing `mecatl.installation.id` OTel
// resource attribute (telemetry-configmap.yaml) — a different id, for a
// different audience, than installIDEnvVar above. It is unconditional for the
// same reason, so appEnv drops it too.
const installationIDEnvVar = "MECATL_INSTALLATION_ID"

// chartOwnedEnvVars are the two unconditional, chart-provisioned environment
// variables every container carries. Both are dropped by appEnv/workloadEnv so
// the pre-existing env-shape assertions below keep asserting exactly what they
// asserted before either id existed.
var chartOwnedEnvVars = []string{installIDEnvVar, installationIDEnvVar}

// maskInstallID neutralises the per-render uuidv4 so two renders can be
// compared for equality everywhere ELSE. See install-id-configmap.yaml.
func maskInstallID(rendered string) string {
	return regexp.MustCompile(`(?m)^  installId: .*$`).ReplaceAllString(rendered, "  installId: MASKED")
}

func appEnv(env []corev1.EnvVar) []corev1.EnvVar {
	return slices.DeleteFunc(slices.Clone(env), func(e corev1.EnvVar) bool {
		return slices.Contains(chartOwnedEnvVars, e.Name)
	})
}

// workloadEnv is the container-taking form of appEnv.
func workloadEnv(container corev1.Container) []corev1.EnvVar {
	return appEnv(container.Env)
}

func TestMecak8sHelmChart_InstallationID(t *testing.T) {
	const explicit = "123e4567-e89b-12d3-a456-426614174000"

	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render defaults: %v\n%s", err, rendered)
	}
	cm := configMapFromRender(t, rendered, "production-mecak8s-telemetry")
	generated := cm.Data["installation-id"]
	if !canonicalUUIDPattern.MatchString(generated) {
		t.Fatalf("generated installation-id = %q, want canonical UUID", generated)
	}
	if generated[14] != '4' {
		t.Fatalf("generated installation-id = %q, want RFC 4122 version 4", generated)
	}
	if !strings.ContainsRune("89ab", rune(generated[19])) {
		t.Fatalf("generated installation-id = %q, want RFC 4122 variant", generated)
	}
	deployment := deploymentFromRender(t, rendered)
	env := deployment.Spec.Template.Spec.Containers[0].Env
	installationEnv := slices.IndexFunc(env, func(v corev1.EnvVar) bool { return v.Name == "MECATL_INSTALLATION_ID" })
	if installationEnv < 0 || env[installationEnv].ValueFrom == nil || env[installationEnv].ValueFrom.ConfigMapKeyRef == nil ||
		env[installationEnv].ValueFrom.ConfigMapKeyRef.Name != "production-mecak8s-telemetry" || env[installationEnv].ValueFrom.ConfigMapKeyRef.Key != "installation-id" {
		t.Fatalf("MECATL_INSTALLATION_ID environment = %#v", env)
	}
	if _, ok := deployment.Spec.Template.Annotations["checksum/telemetry-installation-id"]; ok {
		t.Fatal("generated installation ID unexpectedly produced a pod-template checksum")
	}

	rendered, err = helm(t, append(productionArgs(), "--set", "telemetry.installationID="+explicit)...)
	if err != nil {
		t.Fatalf("render explicit installation ID: %v\n%s", err, rendered)
	}
	if got := configMapFromRender(t, rendered, "production-mecak8s-telemetry").Data["installation-id"]; got != explicit {
		t.Fatalf("explicit installation-id = %q, want %q", got, explicit)
	}
	wantChecksum := fmt.Sprintf("%x", sha256.Sum256([]byte(explicit)))
	if got := deploymentFromRender(t, rendered).Spec.Template.Annotations["checksum/telemetry-installation-id"]; got != wantChecksum {
		t.Fatalf("installation ID checksum = %q, want %q", got, wantChecksum)
	}

	if rendered, err = helm(t, append(productionArgs(), "--set", "telemetry.installationID=not-a-uuid")...); err == nil {
		t.Fatalf("invalid installation ID passed schema validation:\n%s", rendered)
	}
}

func TestMecak8sHelmChart_TelemetryConfigMapNameReservesSuffix(t *testing.T) {
	fullname := strings.Repeat("a", 63)
	rendered, err := helm(t, append(productionArgs(), "--set", "fullnameOverride="+fullname)...)
	if err != nil {
		t.Fatalf("render max-length fullname: %v\n%s", err, rendered)
	}

	want := strings.Repeat("a", 53) + "-telemetry"
	if len(want) != 63 {
		t.Fatalf("test telemetry ConfigMap name length = %d, want 63", len(want))
	}
	configMapFromRender(t, rendered, want)
	env := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Env
	installationEnv := slices.IndexFunc(env, func(v corev1.EnvVar) bool { return v.Name == "MECATL_INSTALLATION_ID" })
	if installationEnv < 0 || env[installationEnv].ValueFrom == nil || env[installationEnv].ValueFrom.ConfigMapKeyRef == nil ||
		env[installationEnv].ValueFrom.ConfigMapKeyRef.Name != want {
		t.Fatalf("MECATL_INSTALLATION_ID environment = %#v, want ConfigMap %q", env, want)
	}
}

func TestMecak8sHelmChart_InstallationIDExtraEnvIsReserved(t *testing.T) {
	args := append(productionArgs(), "--set", "extraEnv[0].name=MECATL_INSTALLATION_ID", "--set", "extraEnv[0].value=forbidden")
	rendered, err := helm(t, args...)
	if err == nil {
		t.Fatalf("reserved installation ID environment rendered successfully:\n%s", rendered)
	}
	if !strings.Contains(rendered, `extraEnv name "MECATL_INSTALLATION_ID" collides`) {
		t.Fatalf("render failure did not identify reserved environment name: %v\n%s", err, rendered)
	}
}

var canonicalUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func pdbFromRender(t *testing.T, rendered string) *policyv1.PodDisruptionBudget {
	t.Helper()
	for _, document := range strings.Split(rendered, "\n---") {
		var meta struct {
			Kind string `yaml:"kind"`
		}
		if err := yaml.Unmarshal([]byte(document), &meta); err != nil || meta.Kind != "PodDisruptionBudget" {
			continue
		}
		var pdb policyv1.PodDisruptionBudget
		if err := yaml.Unmarshal([]byte(document), &pdb); err != nil {
			t.Fatal(err)
		}
		return &pdb
	}
	return nil
}

func TestMecak8sHelmChart_TerminationGracePeriodIsConfigurableAndFitsDefaults(t *testing.T) {
	const (
		defaultShutdownBudgetSeconds int64 = 43
		minimumGracePeriodSeconds    int64 = defaultShutdownBudgetSeconds + 1
	)
	for _, tc := range []struct {
		name string
		args []string
		want int64
	}{
		{name: "default", args: productionArgs(), want: 60},
		{name: "minimum", args: append(productionArgs(), "--set", "terminationGracePeriodSeconds=44"), want: minimumGracePeriodSeconds},
		{name: "override", args: append(productionArgs(), "--set", "terminationGracePeriodSeconds=75"), want: 75},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helm(t, tc.args...)
			if err != nil {
				t.Fatal(err, rendered)
			}
			got := deploymentFromRender(t, rendered).Spec.Template.Spec.TerminationGracePeriodSeconds
			if got == nil || *got != tc.want {
				t.Fatalf("terminationGracePeriodSeconds = %v, want %d", got, tc.want)
			}
		})
	}
	for _, grace := range []int64{1, defaultShutdownBudgetSeconds} {
		args := append(productionArgs(), "--set", fmt.Sprintf("terminationGracePeriodSeconds=%d", grace))
		if rendered, err := helm(t, args...); err == nil {
			t.Fatalf("terminationGracePeriodSeconds=%d rendered below the %ds minimum:\n%s", grace, minimumGracePeriodSeconds, rendered)
		}
	}
	// preStop 3s + drain 15s + gRPC 10s + HTTP 5s + close 5s + telemetry 5s.
	if budget := int64(3 + 15 + 10 + 5 + 5 + 5); budget != defaultShutdownBudgetSeconds {
		t.Fatalf("documented default shutdown budget = %ds, want %ds", budget, defaultShutdownBudgetSeconds)
	}
}

func TestMecak8sHelmChart_ProbeTimeoutsCoverReadinessBound(t *testing.T) {
	const redisReadinessTimeoutSeconds int32 = 2
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatal(err, rendered)
	}
	container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
	for name, probe := range map[string]*corev1.Probe{
		"startup":   container.StartupProbe,
		"readiness": container.ReadinessProbe,
	} {
		if probe == nil || probe.TimeoutSeconds <= redisReadinessTimeoutSeconds {
			t.Fatalf("%s probe timeoutSeconds = %v, want > Redis readiness timeout %ds", name, probe, redisReadinessTimeoutSeconds)
		}
		if probe.FailureThreshold < 1 {
			t.Fatalf("%s probe failureThreshold = %d, want positive", name, probe.FailureThreshold)
		}
	}
	if probe := container.LivenessProbe; probe == nil || probe.TimeoutSeconds != 1 || probe.FailureThreshold != 3 {
		t.Fatalf("liveness probe timing = %#v, want timeoutSeconds=1 and failureThreshold=3", probe)
	}
}

func productionArgs() []string {
	return []string{"template", "production", ".", "--set", "image.tag=v0.0.0", "--set", "redis.endpoint=redis.example.internal:6380", "--set", "redis.credentialsSecret=redis-credentials", "--set", "security.allowUnsafeRealProvider=true", "--set", "guardrails.fromSettings=true"}
}

func secureProductionArgs() []string {
	return []string{"template", "production", ".", "--set", "image.tag=v0.0.0", "--set", "redis.endpoint=redis.example.internal:6380", "--set", "redis.credentialsSecret=redis-credentials", "--set", "tls.enabled=true,tls.secretName=mecak8s-tls", "--set", "oidc.enabled=true,oidc.issuer=https://idp.example.com,oidc.audience=mecatl", "--set", "guardrails.fromSettings=true"}
}

func TestMecak8sHelmChart_RedisFilesystemFlagsAndWorkspaceExclusion(t *testing.T) {
	args := append(productionArgs(), "--set", "redis.filesystem.enabled=true,redis.readLedger.enabled=true")
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatal(err, rendered)
	}
	for _, want := range []string{"--redis-filesystem", "--redis-read-ledger"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Redis filesystem render missing %q", want)
		}
	}
	if strings.Contains(rendered, "--workspace=") {
		t.Fatal("Redis filesystem render unexpectedly contains --workspace")
	}

	args = append(args, "--set", "workspace=/workspace")
	if rendered, err = helm(t, args...); err == nil {
		t.Fatalf("Redis filesystem with mounted workspace rendered successfully:\n%s", rendered)
	}
}

// brokerOAuthArgs layers replicaCount=1 on top of secureProductionArgs, which
// schema-validation now requires whenever mcp.broker.callbackURL is set (I-4:
// broker session/grant/authorization state is process-local, so it cannot be
// shared across replicas). This is the sole entry point every broker-OAuth
// test renders through — see renderOAuthMCPValues.
func brokerOAuthArgs() []string {
	return append(secureProductionArgs(), "--set", "replicaCount=1")
}

// kindVMCPArgs renders the Kind profile with the mecak8s-vmcp fixture's own
// OIDC/TLS overlay layered on top — the shape deploy/mecak8s-vmcp/Taskfile.yml
// actually installs. Never pass values-kind-vmcp.yaml alone or without
// values-kind.yaml first: e2e/k8s's suite installs values-kind.yaml ALONE and
// must stay free of secrets that overlay assumes exist (fixture-ca,
// mecak8s-tls) — see values-kind.yaml's own comment.
func kindVMCPArgs() []string {
	return []string{"template", "kind", ".", "-f", "values-kind.yaml", "-f", "values-kind-vmcp.yaml"}
}

func kindFixtureArgs() []string {
	return []string{"template", "kind", ".", "-f", "values-kind.yaml", "-f", "../../mecak8s-kind/kind-nodeports.yaml"}
}

func kindKeycloakFixtureArgs() []string {
	return append(kindFixtureArgs(), "-f", "values-kind-keycloak.yaml")
}

// TestMecak8sHelmChart_KindProfileAloneHasNoSecretDependency pins the exact
// shape e2e/k8s's Ginkgo suite installs: `helm ... --values values-kind.yaml
// --wait`, with no other overrides and no Secrets/ConfigMaps created beyond
// the namespace. values-kind.yaml alone must render with OIDC/TLS off and no
// NodePort — any of those pull in a Secret (mecak8s-tls, fixture-ca) that
// only the mecak8s-vmcp fixture's own setup creates, and the e2e pod would
// hang mounting a missing volume until the install times out (the regression
// this test exists to catch).

func TestMecak8sHelmChart_KindProfileAloneHasNoSecretDependency(t *testing.T) {
	values, err := os.ReadFile("values-kind.yaml")
	if err != nil {
		t.Fatalf("read Kind values: %v", err)
	}
	for _, want := range []string{
		"mockProvider: true", "endpoint: redis:6379", "credentialsSecret: \"\"",
		"enabled: true", "workspace: /tmp",
	} {
		if !strings.Contains(string(values), want) {
			t.Fatalf("Kind values missing %q", want)
		}
	}

	e2eFiles, err := filepath.Glob(filepath.Join("..", "..", "..", "e2e", "k8s", "*.go"))
	if err != nil {
		t.Fatalf("list e2e files: %v", err)
	}
	e2eText := ""
	for _, path := range e2eFiles {
		body, readErr := os.ReadFile(path)
		if readErr != nil {
			t.Fatalf("read e2e file %s: %v", path, readErr)
		}
		e2eText += string(body)
	}
	if !strings.Contains(e2eText, "values-kind.yaml") || strings.Contains(e2eText, "values-kind-vmcp.yaml") {
		t.Fatal("e2e/k8s must install values-kind.yaml directly, without an operator-fixture overlay")
	}

	rendered, err := helm(t, "template", "kind", ".", "-f", "values-kind.yaml")
	if err != nil {
		t.Fatalf("render Kind profile: %v", err)
	}
	for _, forbidden := range []string{"--oidc-issuer", "--tls-cert", "--tls-key", "mecak8s-tls", "fixture-ca", "secretName:", "type: NodePort", "nodePort:"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("bare Kind render (no fixture overlay) unexpectedly contains %q — e2e/k8s's suite creates no matching Secret and would hang", forbidden)
		}
	}
	for _, want := range []string{"replicas: 2", "- --mock", "--redis-url=redis:6379", "--workspace=/tmp", "type: ClusterIP"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("bare Kind render missing %q", want)
		}
	}
}

func TestMecak8sHelmChart_ProtectedResourceProfile(t *testing.T) {
	rendered, err := helm(t, "template", "profile", ".", "--set", "mockProvider=true,permissionMode=yolo", "--set", "redis.local.enabled=true", "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.com", "--set", "oidc.audience=mecatl", "--set", "oidc.resource=https://api.example.com/mcp", "--set", "oidc.clientID=mecatui", "--set", "oidc.scopes[0]=openid", "--set", "oidc.scopes[1]=profile")
	if err != nil {
		t.Fatalf("render protected-resource profile: %v\n%s", err, rendered)
	}
	deployment := deploymentFromRender(t, rendered)
	args := deployment.Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{"--oidc-resource=https://api.example.com/mcp", "--oidc-client-id=mecatui", "--oidc-scopes=openid,profile"} {
		if !slices.Contains(args, want) {
			t.Fatalf("rendered args missing %q: %v", want, args)
		}
	}
	if rendered, err := helm(t, "template", "profile-ipv6", ".", "--set", "mockProvider=true,permissionMode=yolo", "--set", "redis.local.enabled=true", "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.com", "--set", "oidc.audience=mecatl", "--set-string", "oidc.resource=https://[::1]:8443/mcp", "--set", "oidc.clientID=mecatui"); err != nil {
		t.Fatalf("render valid IPv6 resource with a valid port: %v\n%s", err, rendered)
	} else if want := "--oidc-resource=https://[::1]:8443/mcp"; !strings.Contains(rendered, want) {
		t.Fatalf("valid IPv6 resource render missing %q", want)
	}
	for name, values := range map[string]string{
		"partial":  "oidc.enabled=true,oidc.issuer=https://idp.example.com,oidc.audience=mecatl,oidc.resource=https://api.example.com/mcp",
		"disabled": "oidc.enabled=false,oidc.issuer=https://idp.example.com,oidc.audience=mecatl,oidc.resource=https://api.example.com/mcp,oidc.clientID=mecatui",
		"scope":    "oidc.enabled=true,oidc.issuer=https://idp.example.com,oidc.audience=mecatl,oidc.resource=https://api.example.com/mcp,oidc.clientID=mecatui,oidc.scopes={open%20id}",
	} {
		t.Run(name, func(t *testing.T) {
			if output, err := helm(t, "template", name, ".", "--set", "mockProvider=true,permissionMode=yolo", "--set", values); err == nil {
				t.Fatalf("malformed profile rendered successfully:\n%s", output)
			}
		})
	}
	for name, values := range map[string][]string{
		"userinfo":                  {"oidc.resource=https://user@api.example.com/mcp"},
		"malformed-url":             {"oidc.resource=https://api.example.com/%zz"},
		"comma-resource":            {"oidc.resource=https://api.example.com/mcp,other"},
		"quoted-resource":           {`oidc.resource=https://api.example.com/mcp"`},
		"backslash-resource":        {`oidc.resource=https://api.example.com/mcp\\\\`},
		"dot-segment-resource":      {"oidc.resource=https://api.example.com/a/../b"},
		"encoded-dot-segment":       {"oidc.resource=https://api.example.com/a/%2e%2e/b"},
		"encoded-slash-dot-segment": {"oidc.resource=https://api.example.com/a/%2e%2e%2fb"},
		"empty-host-resource":       {"oidc.resource=https://:443/mcp"},
		"invalid-port-resource":     {"oidc.resource=https://api.example.com:99999/mcp"},
		"non-numeric-port":          {"oidc.resource=https://api.example.com:abc/mcp"},
		"ipv6-invalid-port":         {"oidc.resource=https://[::1]:99999/mcp"},
		"ipv6-non-numeric-port":     {"oidc.resource=https://[::1]:abc/mcp"},
		"format-resource":           {"oidc.resource=https://api.example.com/mcp\u200b"},
		"control-char-resource":     {"oidc.resource=https://api.example.com/mcp\x01"},
		"c1-control-resource":       {"oidc.resource=https://api.example.com/mcp\u0085"},
		"resource-too-long":         {"oidc.resource=https://api.example.com/" + strings.Repeat("a", 1090)},
		"insecure-issuer":           {"oidc.issuer=http://idp.example.com"},
		"empty-host-issuer":         {"oidc.issuer=https:///issuer"},
		"comma-scope":               {"oidc.scopes[0]=openid,profile"},
		"quoted-scope":              {`oidc.scopes[0]=openid"`},
		"backslash-scope":           {`oidc.scopes[0]=openid\\\\`},
	} {
		t.Run(name, func(t *testing.T) {
			args := []string{"template", name, ".", "--set", "mockProvider=true,permissionMode=yolo", "--set", "redis.local.enabled=true", "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.com", "--set", "oidc.audience=mecatl", "--set", "oidc.clientID=mecatui"}
			for _, value := range values {
				args = append(args, "--set-string", value)
			}
			if output, err := helm(t, args...); err == nil {
				t.Fatalf("unsafe profile rendered successfully:\n%s", output)
			}
		})
	}
}

func TestMecak8sHelmChart_OwnerIdentity(t *testing.T) {
	base := []string{"template", "owner", ".", "--set", "mockProvider=true,permissionMode=yolo", "--set", "redis.local.enabled=true", "--set", "oidc.enabled=true,oidc.issuer=https://as1.example.com,oidc.audience=mecatl"}
	rendered, err := helm(t, append(slices.Clone(base), "--set", "oidc.ownerIdentity=sub_id", "--set", "oidc.acceptedClientIDs={mecatui,studio}", "--set", "oidc.resource=https://mecatl.example.com,oidc.clientID=studio")...)
	if err != nil {
		t.Fatalf("render owner identity sub_id: %v\n%s", err, rendered)
	}
	args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{"--oidc-owner-identity=sub_id", "--oidc-accepted-client-ids=mecatui,studio"} {
		if !slices.Contains(args, want) {
			t.Fatalf("rendered args missing %q: %v", want, args)
		}
	}

	for name, extra := range map[string][]string{"default": nil, "empty": {"--set", "oidc.ownerIdentity="}} {
		rendered, err = helm(t, append(slices.Clone(base), extra...)...)
		if err != nil {
			t.Fatalf("render %s owner identity: %v\n%s", name, err, rendered)
		}
		for _, arg := range deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args {
			if strings.HasPrefix(arg, "--oidc-owner-identity") || strings.HasPrefix(arg, "--oidc-accepted-client-ids") {
				t.Fatalf("%s owner identity rendered %v", name, arg)
			}
		}
	}

	unknown := append(slices.Clone(base), "--set", "oidc.ownerIdentity=upstream_subject", "--set", "oidc.acceptedClientIDs={mecatui}")
	if output, err := helm(t, unknown...); err == nil || !strings.Contains(output, "ownerIdentity") {
		t.Fatalf("schema: render = %v, want ownerIdentity enum failure:\n%s", err, output)
	}
	// The template rule backs the schema enum when schema validation is skipped.
	const wantUnknown = `oidc.ownerIdentity "upstream_subject" is not supported; accepted values: sub_id`
	if output, err := helm(t, append(unknown, "--skip-schema-validation")...); err == nil || !strings.Contains(output, wantUnknown) {
		t.Fatalf("template: render = %v, want failure %q:\n%s", err, wantUnknown, output)
	}

	// The identity broker is enabled only through identityBroker.enabled, which
	// also renders its single replica: extraArgs may not enable it in any
	// spelling, whatever the owner identity, OIDC, or identityBroker.enabled.
	for _, arg := range []string{"--enable-identity-broker", "-enable-identity-broker", "--enable-identity-broker=true", "-enable-identity-broker=1", "--enable-identity-broker=false"} {
		want := fmt.Sprintf("extraArgs entry %q enables the identity broker without the single replica it needs; remove it and set identityBroker.enabled=true", arg)
		for name, extra := range map[string][]string{
			"without owner identity": nil,
			"with owner identity":    {"--set", "oidc.ownerIdentity=sub_id", "--set", "oidc.acceptedClientIDs={mecatui}"},
			"without OIDC":           {"--set", "oidc.enabled=false"},
			"with the broker on":     {"--set", "oidc.ownerIdentity=sub_id", "--set", "oidc.acceptedClientIDs={mecatui}", "--set", "identityBroker.enabled=true,replicaCount=1", "--set-string", "extraArgs[1]=--no-shell"},
		} {
			args := slices.Concat(base, []string{"--set-string", "extraArgs[0]=" + arg}, extra)
			if output, err := helm(t, args...); err == nil || !strings.Contains(output, want) {
				t.Fatalf("extraArgs %s %s: render = %v, want failure %q:\n%s", arg, name, err, want, output)
			}
		}
	}

	const badEntry = "must be non-blank and contain no surrounding spaces, commas, control, or Unicode format characters"
	for name, tc := range map[string]struct {
		values []string
		want   string
	}{
		"without client IDs":        {[]string{"oidc.ownerIdentity=sub_id"}, "oidc.ownerIdentity=sub_id requires at least one oidc.acceptedClientIDs entry"},
		"client IDs without it":     {[]string{"oidc.acceptedClientIDs={mecatui}"}, "oidc.acceptedClientIDs requires oidc.ownerIdentity=sub_id"},
		"without OIDC":              {[]string{"oidc.enabled=false,oidc.ownerIdentity=sub_id", "oidc.acceptedClientIDs={mecatui}"}, "oidc.ownerIdentity requires oidc.enabled=true"},
		"comma in client ID":        {[]string{"oidc.ownerIdentity=sub_id", "oidc.acceptedClientIDs[0]=mecatui\\,studio"}, badEntry},
		"padded client ID":          {[]string{"oidc.ownerIdentity=sub_id", "oidc.acceptedClientIDs[0]= mecatui"}, badEntry},
		"control char in client ID": {[]string{"oidc.ownerIdentity=sub_id", "oidc.acceptedClientIDs[0]=mecatui\x01"}, badEntry},
		"advertised client ID not accepted": {
			[]string{"oidc.ownerIdentity=sub_id", "oidc.acceptedClientIDs={studio}", "oidc.resource=https://mecatl.example.com,oidc.clientID=mecatui"},
			`oidc.clientID "mecatui" must be listed in oidc.acceptedClientIDs when oidc.ownerIdentity is sub_id`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			args := slices.Clone(base)
			for _, value := range tc.values {
				args = append(args, "--set", value)
			}
			output, err := helm(t, args...)
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("render = %v, want failure %q:\n%s", err, tc.want, output)
			}
		})
	}
}

// identityBrokerBase is the identity broker's required values: its trust
// domain, audience, and agent issuer key.
const identityBrokerBase = "identityBroker.trustDomain=agents.example.com,identityBroker.audience=https://broker.example.com," +
	"identityBroker.keys.agentIssuer.secretName=ib-agent,identityBroker.keys.agentIssuer.key=key.pem"

// identityBrokerAS1Keys are the keys a hosted AS-1 requires.
const identityBrokerAS1Keys = "identityBroker.keys.brokerClient.secretName=ib-client,identityBroker.keys.brokerClient.key=key.pem," +
	"identityBroker.keys.brokerClient.keySet.secretName=ib-client,identityBroker.keys.brokerClient.keySet.key=jwks.json," +
	"identityBroker.keys.as1Signing.secretName=ib-as1,identityBroker.keys.as1Signing.key=signing.pem"

// identityBrokerConfigFromRender is the identity broker's configuration file
// in rendered's ConfigMap, as written.
func identityBrokerConfigFromRender(t *testing.T, rendered string) string {
	t.Helper()
	for _, document := range strings.Split(rendered, "\n---") {
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal([]byte(document), &cm); err != nil || cm.Kind != "ConfigMap" || !strings.HasSuffix(cm.Name, "-identity-broker") {
			continue
		}
		return cm.Data["identity-broker.json"]
	}
	t.Fatal("rendered chart has no identity broker ConfigMap")
	return ""
}

// TestMecak8sHelmChart_IdentityBrokerConfigAndKeys pins the identity broker's
// configuration file and the read-only projection of its key Secrets to the
// paths the file names; with the broker off, neither renders.
func TestMecak8sHelmChart_IdentityBrokerConfigAndKeys(t *testing.T) {
	rendered, err := helm(t, "template", "ib", ".", "-f", "ci/production-identity-broker-values.yaml")
	if err != nil {
		t.Fatalf("render: %v\n%s", err, rendered)
	}
	const dir = "/var/run/secrets/identity-broker/"
	want := map[string]any{
		"trust_domain": "agents.example.com", "audience": "https://mecatl.example.com/identity-broker",
		"keys": map[string]any{
			"agent_issuer":  map[string]any{"key_file": dir + "agent-issuer/key.pem"},
			"broker_client": map[string]any{"key_file": dir + "broker-client/key.pem", "key_set_file": dir + "broker-client-key-set/jwks.json"},
			"as1_signing":   map[string]any{"key_file": dir + "as1-signing/signing-key.pem"},
		},
	}
	raw := identityBrokerConfigFromRender(t, rendered)
	var got map[string]any
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("identity-broker.json: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("identity-broker.json = %v, want %v", got, want)
	}
	// mecak8s loads the rendered file: with every path moved under a test
	// directory holding real keys, the broker's own loader accepts it, so a
	// field the chart and the loader name differently fails here.
	keys := t.TempDir()
	writeKey := func(rel string) string {
		path := filepath.Join(keys, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	client := brokerconfigtest.NewKey(t)
	brokerconfigtest.WriteKey(t, writeKey("agent-issuer/key.pem"), brokerconfigtest.NewKey(t))
	brokerconfigtest.WriteKey(t, writeKey("broker-client/key.pem"), client)
	brokerconfigtest.WriteKeySet(t, writeKey("broker-client-key-set/jwks.json"), client)
	brokerconfigtest.WriteKey(t, writeKey("as1-signing/signing-key.pem"), brokerconfigtest.NewKey(t))
	configFile := filepath.Join(t.TempDir(), "identity-broker.json")
	if err := os.WriteFile(configFile, []byte(strings.ReplaceAll(raw, dir, keys+"/")), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := brokerconfig.Load(configFile, brokerconfig.Host{AS1: true})
	if err != nil {
		t.Fatalf("brokerconfig.Load of the rendered file: %v", err)
	}
	if loaded.Config.TrustDomain != "agents.example.com" || loaded.Config.Audience != "https://mecatl.example.com/identity-broker" {
		t.Fatalf("loaded configuration = %+v, want the values'", loaded.Config)
	}
	spec := deploymentFromRender(t, rendered).Spec.Template.Spec
	if !slices.Contains(spec.Containers[0].Args, "--identity-broker-config=/etc/mecatl-identity-broker/identity-broker.json") {
		t.Fatalf("args %v lack the configuration file", spec.Containers[0].Args)
	}
	for name, path := range map[string]string{"identity-broker-config": "/etc/mecatl-identity-broker", "identity-broker-keys": "/var/run/secrets/identity-broker"} {
		m := slices.IndexFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == name })
		if m < 0 || !spec.Containers[0].VolumeMounts[m].ReadOnly || spec.Containers[0].VolumeMounts[m].MountPath != path {
			t.Fatalf("volume %s is not mounted read-only at %s: %+v", name, path, spec.Containers[0].VolumeMounts)
		}
	}
	i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "identity-broker-keys" })
	if i < 0 || spec.Volumes[i].Projected == nil || spec.Volumes[i].Projected.DefaultMode == nil || *spec.Volumes[i].Projected.DefaultMode != 0o440 {
		t.Fatalf("identity-broker-keys is not a 0440 projected volume: %+v", spec.Volumes)
	}
	projected := map[string]string{}
	for _, source := range spec.Volumes[i].Projected.Sources {
		for _, item := range source.Secret.Items {
			projected[item.Path] = source.Secret.Name + "/" + item.Key
		}
	}
	wantProjected := map[string]string{
		"agent-issuer/key.pem": "identity-broker-agent-issuer/key.pem", "broker-client/key.pem": "identity-broker-client/key.pem",
		"broker-client-key-set/jwks.json": "identity-broker-client/jwks.json", "as1-signing/signing-key.pem": "as1-signing-key/signing-key.pem",
	}
	if !reflect.DeepEqual(projected, wantProjected) {
		t.Fatalf("projected keys = %v, want %v", projected, wantProjected)
	}

	// With the broker off, nothing about it renders and no value is required.
	off, err := helm(t, "template", "off", ".", "--set", "mockProvider=true,permissionMode=yolo", "--set", "redis.local.enabled=true")
	if err != nil {
		t.Fatalf("render with the broker off: %v\n%s", err, off)
	}
	if strings.Contains(off, "identity-broker") {
		t.Fatal("the chart rendered identity broker resources with identityBroker.enabled=false")
	}
}

// TestMecak8sHelmChart_IdentityBrokerOnlyConfigLoads loads the configuration
// file a broker without AS-1 renders through the broker's own loader, as a
// process with no hosted AS-1 does: the file names only the agent issuer key,
// and nothing in it asks for a broker client key or an AS-1 signing key.
func TestMecak8sHelmChart_IdentityBrokerOnlyConfigLoads(t *testing.T) {
	rendered, err := helm(t, "template", "broker", ".", "--set", "mockProvider=true,permissionMode=yolo,replicaCount=1", "--set", "redis.local.enabled=true",
		"--set", "identityBroker.enabled=true", "--set", identityBrokerBase, "--set", "extraArgs={--no-shell}")
	if err != nil {
		t.Fatalf("render: %v\n%s", err, rendered)
	}
	const dir = "/var/run/secrets/identity-broker/"
	raw := identityBrokerConfigFromRender(t, rendered)
	var got struct {
		Keys map[string]any `json:"keys"`
	}
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("identity-broker.json: %v", err)
	}
	if len(got.Keys) != 1 || got.Keys["agent_issuer"] == nil {
		t.Fatalf("keys in the broker-only file = %v, want only agent_issuer", got.Keys)
	}
	keys := t.TempDir()
	keyFile := filepath.Join(keys, "agent-issuer", "key.pem")
	if err := os.MkdirAll(filepath.Dir(keyFile), 0o700); err != nil {
		t.Fatal(err)
	}
	brokerconfigtest.WriteKey(t, keyFile, brokerconfigtest.NewKey(t))
	configFile := filepath.Join(t.TempDir(), "identity-broker.json")
	if err := os.WriteFile(configFile, []byte(strings.ReplaceAll(raw, dir, keys+"/")), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := brokerconfig.Load(configFile, brokerconfig.Host{})
	if err != nil {
		t.Fatalf("brokerconfig.Load of the broker-only file: %v", err)
	}
	// Only fields are printed: the loaded value holds the parsed private key.
	if loaded.Config.TrustDomain != "agents.example.com" || loaded.Keys.BrokerClient != nil || loaded.AS1SigningKeyFile != "" {
		t.Fatalf("loaded trust domain %q, broker client key present %v, AS-1 signing key file %q; want the values' trust domain and neither key",
			loaded.Config.TrustDomain, loaded.Keys.BrokerClient != nil, loaded.AS1SigningKeyFile)
	}
}

// TestMecak8sHelmChart_IdentityBrokerConfigChecksumDrivesRollout: the broker
// reads its configuration file only at startup, so a change to it rolls the
// pods, and a user's podAnnotations entry cannot replace the chart's checksum.
func TestMecak8sHelmChart_IdentityBrokerConfigChecksumDrivesRollout(t *testing.T) {
	checksum := func(set ...string) string {
		t.Helper()
		args := []string{"template", "ib", ".", "-f", "ci/production-identity-broker-values.yaml"}
		for _, value := range set {
			args = append(args, "--set", value)
		}
		rendered, err := helm(t, args...)
		if err != nil {
			t.Fatalf("render: %v\n%s", err, rendered)
		}
		return deploymentFromRender(t, rendered).Spec.Template.Annotations["checksum/identity-broker-config"]
	}
	first := checksum()
	if first == "" {
		t.Fatal("the chart rendered no checksum/identity-broker-config annotation")
	}
	for name, set := range map[string]string{
		"trust domain":  "identityBroker.trustDomain=agents2.example.com",
		"key file name": "identityBroker.keys.agentIssuer.key=next.pem",
	} {
		if changed := checksum(set); changed == "" || changed == first {
			t.Errorf("changing the %s left checksum %q; a configuration change must roll the pods", name, changed)
		}
	}
	if overridden := checksum(`podAnnotations.checksum/identity-broker-config=user`); overridden != first {
		t.Errorf("checksum with a user podAnnotations entry = %q, want the chart's %q", overridden, first)
	}
}

func TestMecak8sHelmChart_IdentityBrokerAS1(t *testing.T) {
	base := []string{"template", "as1", ".", "--set", "mockProvider=true,permissionMode=yolo,replicaCount=1", "--set", "redis.local.enabled=true",
		"--set", "extraArgs={--no-shell}",
		"--set", "oidc.enabled=true,oidc.audience=https://mecatl.example.com/api,oidc.ownerIdentity=sub_id,oidc.resource=https://mecatl.example.com",
		"--set", "identityBroker.enabled=true,identityBroker.subjectClaim=sub",
		"--set", identityBrokerBase,
		"--set", identityBrokerAS1Keys,
		"--set", "identityBroker.as1.issuer=https://mecatl.example.com/as1,identityBroker.as1.tuiClientID=mecatui",
		"--set", "identityBroker.as1.upstream.issuer=https://login.example.com/tenant/v2.0,identityBroker.as1.upstream.clientID=as1"}
	with := func(values ...string) []string {
		args := slices.Clone(base)
		for _, value := range values {
			args = append(args, "--set", value)
		}
		return args
	}

	// mecak8s derives the unset OIDC issuer, client ID, and accepted client IDs
	// from AS-1; the chart renders the same values.
	rendered, err := helm(t, base...)
	if err != nil {
		t.Fatalf("render minimal AS-1: %v\n%s", err, rendered)
	}
	deployment := deploymentFromRender(t, rendered)
	args := deployment.Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{
		"--oidc-issuer=https://mecatl.example.com/as1", "--oidc-client-id=mecatui", "--oidc-accepted-client-ids=mecatui", "--oidc-owner-identity=sub_id",
		"--enable-identity-broker", "--identity-broker-config=/etc/mecatl-identity-broker/identity-broker.json", "--identity-broker-as1-issuer=https://mecatl.example.com/as1", "--identity-broker-as1-tui-client-id=mecatui",
		"--identity-broker-as1-upstream-issuer=https://login.example.com/tenant/v2.0", "--identity-broker-as1-upstream-client-id=as1",
		"--identity-broker-subject-claim=sub",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("rendered args missing %q: %v", want, args)
		}
	}
	for _, arg := range args {
		if strings.HasPrefix(arg, "--identity-broker-as1-signing-key-file") || strings.HasPrefix(arg, "--identity-broker-as1-upstream-client-secret-file") ||
			strings.HasPrefix(arg, "--identity-broker-as1-upstream-ca-file") || strings.HasPrefix(arg, "--identity-broker-as1-upstream-allow-private-addresses") {
			t.Fatalf("minimal AS-1 rendered optional flag %q", arg)
		}
	}
	if deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType {
		t.Fatalf("identity broker strategy = %q, want Recreate", deployment.Spec.Strategy.Type)
	}

	// Explicit OIDC values equal to the derived ones, and the optional values.
	rendered, err = helm(t, with(
		"oidc.issuer=https://mecatl.example.com/as1", "oidc.clientID=mecatui", "oidc.acceptedClientIDs={studio,mecatui}",
		"identityBroker.subjectClaim=oid",
		"identityBroker.as1.upstream.clientSecret.secretName=as1-upstream", "identityBroker.as1.upstream.clientSecret.key=client-secret",
		"identityBroker.as1.upstream.caSecret.secretName=as1-upstream-ca", "identityBroker.as1.upstream.caSecret.key=ca.crt",
		"identityBroker.as1.upstream.allowPrivateAddresses=true",
	)...)
	if err != nil {
		t.Fatalf("render full AS-1: %v\n%s", err, rendered)
	}
	spec := deploymentFromRender(t, rendered).Spec.Template.Spec
	args = spec.Containers[0].Args
	for _, want := range []string{
		"--oidc-accepted-client-ids=studio,mecatui", "--identity-broker-subject-claim=oid",
		"--identity-broker-as1-upstream-client-secret-file=/var/run/secrets/as1-upstream-client-secret/client-secret",
		"--identity-broker-as1-upstream-ca-file=/var/run/secrets/as1-upstream-ca/ca.crt",
		"--identity-broker-as1-upstream-allow-private-addresses",
	} {
		if !slices.Contains(args, want) {
			t.Fatalf("rendered args missing %q: %v", want, args)
		}
	}
	if n := len(slices.DeleteFunc(slices.Clone(args), func(arg string) bool { return arg != "--enable-identity-broker" })); n != 1 {
		t.Fatalf("--enable-identity-broker rendered %d times: %v", n, args)
	}
	for volume, secret := range map[string]struct{ name, key string }{"as1-upstream-client-secret": {"as1-upstream", "client-secret"}, "as1-upstream-ca": {"as1-upstream-ca", "ca.crt"}} {
		i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == volume })
		if i < 0 || spec.Volumes[i].Secret == nil || spec.Volumes[i].Secret.SecretName != secret.name || len(spec.Volumes[i].Secret.Items) != 1 || spec.Volumes[i].Secret.Items[0].Key != secret.key {
			t.Fatalf("volume %s does not project %s/%s: %+v", volume, secret.name, secret.key, spec.Volumes)
		}
		m := slices.IndexFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == volume })
		if m < 0 || !spec.Containers[0].VolumeMounts[m].ReadOnly || spec.Containers[0].VolumeMounts[m].MountPath != "/var/run/secrets/"+volume {
			t.Fatalf("volume %s is not mounted read-only at /var/run/secrets/%s: %+v", volume, volume, spec.Containers[0].VolumeMounts)
		}
	}

	// The identity broker without AS-1 keeps the company IdP as the OIDC issuer,
	// and, like mecak8s, needs no OIDC at all.
	brokerOnly := []string{"template", "broker", ".", "--set", "mockProvider=true,permissionMode=yolo,replicaCount=1", "--set", "redis.local.enabled=true",
		"--set", "identityBroker.enabled=true", "--set", identityBrokerBase}
	for name, extra := range map[string][]string{
		"with OIDC":                  {"--set", "extraArgs={--no-shell}", "--set", "oidc.enabled=true,oidc.issuer=https://as1.example.com,oidc.audience=mecatl,oidc.ownerIdentity=sub_id", "--set", "oidc.acceptedClientIDs={mecatui}"},
		"without OIDC":               {"--set", "extraArgs={--no-shell}"},
		"-no-shell":                  {"--set", "extraArgs={-no-shell}"},
		"no-shell=1":                 {"--set", "extraArgs={--no-shell=1}"},
		"shell=":                     {"--set-string", "extraArgs[0]=--shell="},
		"shell-less Redis workspace": {"--set", "redis.filesystem.enabled=true"},
	} {
		rendered, err = helm(t, slices.Concat(brokerOnly, extra)...)
		if err != nil {
			t.Fatalf("render broker without AS-1 %s: %v\n%s", name, err, rendered)
		}
		args = deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
		if !slices.Contains(args, "--enable-identity-broker") || slices.ContainsFunc(args, func(arg string) bool {
			return strings.HasPrefix(arg, "--identity-broker-as1-") || strings.HasPrefix(arg, "--identity-broker-subject-claim")
		}) {
			t.Fatalf("broker without AS-1 %s rendered %v", name, args)
		}
	}
	for name, extra := range map[string][]string{
		"no shell flag":           nil,
		"no-shell turned off":     {"--set", "extraArgs={--no-shell,--no-shell=false}"},
		"non-empty shell":         {"--set", "extraArgs={--shell=/bin/bash}"},
		"shell value next":        {"--set", "extraArgs={--shell,/bin/bash}"},
		"shell reset after empty": {"--set-string", "extraArgs[0]=--shell=", "--set-string", "extraArgs[1]=-shell=/bin/sh"},
	} {
		if output, err := helm(t, slices.Concat(brokerOnly, extra)...); err == nil || !strings.Contains(output, "identityBroker.enabled requires no shell in the mecak8s process") {
			t.Fatalf("render broker %s = %v, want the shell refusal:\n%s", name, err, output)
		}
	}

	for name, tc := range map[string]struct {
		args []string
		want string
	}{
		"AS-1 without OIDC":                {with("oidc.enabled=false"), "identityBroker.as1.issuer requires oidc.enabled=true"},
		"broker without owner identity":    {with("oidc.ownerIdentity="), "identityBroker.enabled with oidc.enabled requires oidc.ownerIdentity=sub_id"},
		"broker with a shell":              {with("extraArgs[0]=--shell=/bin/sh"), "identityBroker.enabled requires no shell in the mecak8s process"},
		"subject claim without AS-1":       {with("identityBroker.subjectClaim=oid", "identityBroker.as1.issuer=", "identityBroker.as1.tuiClientID=", "identityBroker.as1.upstream.issuer=", "identityBroker.as1.upstream.clientID="), "identityBroker.subjectClaim requires identityBroker.as1.issuer"},
		"AS-1 without subject claim":       {with("identityBroker.subjectClaim="), "identityBroker.subjectClaim is required when identityBroker.as1.issuer is set: oid for Microsoft Entra ID, or sub for an identity provider whose sub is the same across applications"},
		"broker flag also in extraArgs":    {with("extraArgs[0]=--enable-identity-broker"), `extraArgs entry "--enable-identity-broker" enables the identity broker without the single replica it needs`},
		"AS-1 flag also in extraArgs":      {with("extraArgs[0]=-identity-broker-as1-issuer=https://x.example.com"), `extraArgs entry "-identity-broker-as1-issuer=https://x.example.com" sets an identity broker flag`},
		"subject claim in extraArgs":       {with("extraArgs[0]=--identity-broker-subject-claim=oid"), `extraArgs entry "--identity-broker-subject-claim=oid" sets an identity broker flag`},
		"AS-1 without broker":              {with("identityBroker.enabled=false"), "identityBroker.as1.issuer requires identityBroker.enabled=true"},
		"AS-1 values without issuer":       {with("identityBroker.as1.issuer=", "identityBroker.subjectClaim="), "identityBroker.as1 values require identityBroker.as1.issuer"},
		"without TUI client ID":            {with("identityBroker.as1.tuiClientID="), "identityBroker.as1.tuiClientID is required"},
		"without upstream issuer":          {with("identityBroker.as1.upstream.issuer="), "identityBroker.as1.upstream.issuer is required"},
		"without upstream client ID":       {with("identityBroker.as1.upstream.clientID="), "identityBroker.as1.upstream.clientID is required"},
		"plain HTTP issuer":                {with("identityBroker.as1.issuer=http://mecatl.example.com/as1"), "identityBroker.as1.issuer must be an https URL"},
		"upstream issuer with query":       {with("identityBroker.as1.upstream.issuer=https://login.example.com?x=1"), "identityBroker.as1.upstream.issuer must be an https URL"},
		"without audience":                 {with("oidc.audience="), "oidc.audience is required with identityBroker.as1.issuer"},
		"plain-word audience":              {with("oidc.audience=mecatl"), "oidc.audience must be an absolute http or https URL"},
		"audience with a fragment":         {with("oidc.audience=https://mecatl.example.com/api#x"), "oidc.audience must be an absolute http or https URL"},
		"without resource":                 {with("oidc.resource="), "oidc.resource is required with identityBroker.as1.issuer"},
		"private HTTPS issuer":             {with("oidc.allowPrivateHTTPSIssuer=true", "oidc.caSecret=ca", "oidc.caKey=ca.crt"), "oidc.allowPrivateHTTPSIssuer cannot be used with identityBroker.as1.issuer"},
		"foreign JWKS URI":                 {with("oidc.jwksURI=https://idp.example.com/keys"), "oidc.jwksURI cannot be used with identityBroker.as1.issuer"},
		"AS-1's own JWKS URI":              {with("oidc.jwksURI=https://mecatl.example.com/as1/.well-known/jwks.json"), "oidc.jwksURI cannot be used with identityBroker.as1.issuer"},
		"different OIDC issuer":            {with("oidc.issuer=https://idp.example.com"), "oidc.issuer must be empty or equal identityBroker.as1.issuer"},
		"different OIDC client ID":         {with("oidc.clientID=studio"), "oidc.clientID must be empty or equal identityBroker.as1.tuiClientID"},
		"accepted IDs without TUI":         {with("oidc.acceptedClientIDs={studio}"), "oidc.acceptedClientIDs must include identityBroker.as1.tuiClientID"},
		"config flag in extraArgs":         {with("extraArgs[0]=--identity-broker-config=/x.json"), `extraArgs entry "--identity-broker-config=/x.json" sets an identity broker flag`},
		"without trust domain":             {with("identityBroker.trustDomain="), "identityBroker.trustDomain is required when identityBroker.enabled is true"},
		"without broker audience":          {with("identityBroker.audience="), "identityBroker.audience is required when identityBroker.enabled is true"},
		"without agent issuer key":         {with("identityBroker.keys.agentIssuer.secretName=", "identityBroker.keys.agentIssuer.key="), "identityBroker.keys.agentIssuer is required when identityBroker.enabled is true"},
		"agent issuer Secret without key":  {with("identityBroker.keys.agentIssuer.key="), "identityBroker.keys.agentIssuer.key is required"},
		"AS-1 without broker client key":   {with("identityBroker.keys.brokerClient.secretName=", "identityBroker.keys.brokerClient.key=", "identityBroker.keys.brokerClient.keySet.secretName=", "identityBroker.keys.brokerClient.keySet.key="), "identityBroker.keys.brokerClient is required when identityBroker.as1.issuer is set"},
		"broker client key without set":    {with("identityBroker.keys.brokerClient.keySet.secretName=", "identityBroker.keys.brokerClient.keySet.key="), "identityBroker.keys.brokerClient and identityBroker.keys.brokerClient.keySet are required together"},
		"AS-1 without its signing key":     {with("identityBroker.keys.as1Signing.secretName=", "identityBroker.keys.as1Signing.key="), "identityBroker.keys.as1Signing is required when identityBroker.as1.issuer is set"},
		"broker values without the broker": {with("identityBroker.enabled=false", "identityBroker.subjectClaim=", "identityBroker.as1.issuer=", "identityBroker.as1.tuiClientID=", "identityBroker.as1.upstream.issuer=", "identityBroker.as1.upstream.clientID="), "identityBroker.trustDomain, audience, and keys require identityBroker.enabled=true"},
		"client secret key without name":   {with("identityBroker.as1.upstream.clientSecret.key=client-secret"), "identityBroker.as1.upstream.clientSecret.secretName is required"},
		"upstream CA Secret without key":   {with("identityBroker.as1.upstream.caSecret.secretName=as1-upstream-ca"), "identityBroker.as1.upstream.caSecret.key is required"},
		"upstream CA key without name":     {with("identityBroker.as1.upstream.caSecret.key=ca.crt"), "identityBroker.as1.upstream.caSecret.secretName is required"},
		"private addresses without CA":     {with("identityBroker.as1.upstream.allowPrivateAddresses=true"), "identityBroker.as1.upstream.allowPrivateAddresses requires identityBroker.as1.upstream.caSecret"},
		"upstream CA without issuer":       {with("identityBroker.as1.issuer=", "identityBroker.subjectClaim=", "identityBroker.as1.tuiClientID=", "identityBroker.as1.upstream.issuer=", "identityBroker.as1.upstream.clientID=", "identityBroker.as1.upstream.caSecret.secretName=ca", "identityBroker.as1.upstream.caSecret.key=ca.crt"), "identityBroker.as1 values require identityBroker.as1.issuer"},
		"private addresses without issuer": {with("identityBroker.as1.issuer=", "identityBroker.subjectClaim=", "identityBroker.as1.tuiClientID=", "identityBroker.as1.upstream.issuer=", "identityBroker.as1.upstream.clientID=", "identityBroker.as1.upstream.allowPrivateAddresses=true"), "identityBroker.as1 values require identityBroker.as1.issuer"},
		"two replicas":                     {with("replicaCount=2"), "replicaCount"},
	} {
		t.Run(name, func(t *testing.T) {
			output, err := helm(t, tc.args...)
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("render = %v, want failure %q:\n%s", err, tc.want, output)
			}
		})
	}
}

func TestMecak8sHelmChart_EdgeTerminatedTLS(t *testing.T) {
	rendered, err := helm(t, "template", "production", ".", "-f", "ci/production-edge-tls-values.yaml")
	if err != nil {
		t.Fatalf("render edge TLS fixture: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	for _, want := range []string{"--oidc-issuer=https://idp.example.com", "--oidc-audience=mecatl", "--oidc-max-jwks-staleness=1h"} {
		if !slices.Contains(container.Args, want) {
			t.Fatalf("edge TLS args missing %q: %q", want, container.Args)
		}
	}
	for _, absent := range []string{"--tls-cert=", "--tls-key="} {
		if slices.ContainsFunc(container.Args, func(arg string) bool { return strings.HasPrefix(arg, absent) }) {
			t.Fatalf("edge TLS args unexpectedly contain %q: %q", absent, container.Args)
		}
	}
	if deployment.Spec.Template.Annotations["mecatl.stacklok.com/tls-terminated-upstream"] != "true" || deployment.Spec.Template.Annotations["checksum/mcp-profile"] == "" || len(deployment.Spec.Template.Annotations) != 2 {
		t.Fatalf("edge TLS annotations = %#v", deployment.Spec.Template.Annotations)
	}
	if _, ok := deployment.Spec.Template.Annotations["mecatl.stacklok.com/unsafe-real-provider"]; ok {
		t.Fatal("edge TLS render carries unsafe annotation")
	}
	if slices.ContainsFunc(deployment.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool { return volume.Name == "tls" }) {
		t.Fatal("edge TLS render includes a pod TLS Secret volume")
	}
	if slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.Name == "tls" }) {
		t.Fatal("edge TLS render includes a pod TLS Secret volume mount")
	}
	for _, probe := range []*corev1.Probe{container.StartupProbe, container.ReadinessProbe, container.LivenessProbe} {
		if probe == nil || probe.HTTPGet == nil || probe.HTTPGet.Scheme != corev1.URISchemeHTTP {
			t.Fatalf("edge TLS probe = %#v, want HTTP", probe)
		}
	}
	if container.Lifecycle == nil || container.Lifecycle.PreStop == nil || container.Lifecycle.PreStop.HTTPGet == nil || container.Lifecycle.PreStop.HTTPGet.Scheme != corev1.URISchemeHTTP {
		t.Fatalf("edge TLS preStop = %#v, want HTTP", container.Lifecycle)
	}
	service := serviceFromRender(t, rendered)
	if service.Spec.Type != corev1.ServiceTypeClusterIP {
		t.Fatalf("edge TLS Service type = %q, want ClusterIP", service.Spec.Type)
	}
	for _, port := range service.Spec.Ports {
		if port.Name == "grpc" {
			if port.AppProtocol == nil || *port.AppProtocol != "kubernetes.io/h2c" {
				t.Fatalf("edge TLS gRPC Service port = %#v, want kubernetes.io/h2c", port)
			}
			continue
		}
		if port.AppProtocol != nil {
			t.Fatalf("edge TLS non-gRPC Service port %q has appProtocol %q", port.Name, *port.AppProtocol)
		}
	}
}

func TestMecak8sHelmChart_EdgeFixtureRendersNoExternalBoundaryResources(t *testing.T) {
	fixtures := []struct {
		name string
		args []string
	}{
		{"production edge TLS", []string{"template", "production", ".", "-f", "ci/production-edge-tls-values.yaml"}},
		{"production", []string{"template", "production", ".", "-f", "ci/production-values.yaml"}},
		{"production OIDC", []string{"template", "production", ".", "-f", "ci/production-oidc-values.yaml"}},
		{"production TLS", []string{"template", "production", ".", "-f", "ci/production-tls-values.yaml"}},
		{"config mount", []string{"template", "config-mount", ".", "-f", "ci/config-mount-values.yaml"}},
		{"Kind", []string{"template", "kind", ".", "-f", "values-kind.yaml"}},
		{"Kind NodePort", kindFixtureArgs()},
		{"Kind Keycloak", kindKeycloakFixtureArgs()},
		{"Kind vMCP", kindVMCPArgs()},
	}
	for _, fixture := range fixtures {
		t.Run(fixture.name, func(t *testing.T) {
			rendered, err := helm(t, fixture.args...)
			if err != nil {
				t.Fatalf("render fixture: %v", err)
			}
			for _, document := range strings.Split(rendered, "\n---") {
				var meta struct {
					Kind     string `yaml:"kind"`
					Metadata struct {
						Name string `yaml:"name"`
					} `yaml:"metadata"`
				}
				if err := yaml.Unmarshal([]byte(document), &meta); err != nil {
					t.Fatal(err)
				}
				switch meta.Kind {
				case "Gateway", "HTTPRoute", "GRPCRoute", "TLSRoute", "Route", "Certificate", "BackendTrafficPolicy":
					t.Fatalf("fixture unexpectedly renders platform-owned %s", meta.Kind)
				case "NetworkPolicy":
					if !strings.HasSuffix(meta.Metadata.Name, "-raw-driver") {
						t.Fatalf("fixture unexpectedly renders general NetworkPolicy %q", meta.Metadata.Name)
					}
				}
			}
		})
	}
}

func TestMecak8sHelmChart_HasNoAffinityPolicySurface(t *testing.T) {
	schemaJSON, err := os.ReadFile("values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	if _, ok := schema.Properties["affinity"]; !ok {
		t.Fatal("values schema removed the unrelated Kubernetes pod scheduling affinity")
	}
	for _, forbidden := range []string{"gateway", "sessionAffinity", "session_affinity"} {
		if _, ok := schema.Properties[forbidden]; ok {
			t.Fatalf("values schema exposes forbidden Gateway affinity property %q", forbidden)
		}
	}

	valuesYAML, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	valuesJSON, err := yaml.YAMLToJSON(valuesYAML)
	if err != nil {
		t.Fatal(err)
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal(valuesJSON, &values); err != nil {
		t.Fatal(err)
	}
	if got, ok := values["affinity"]; !ok || string(got) != "{}" {
		t.Fatalf("default pod scheduling affinity = %s, present = %v; want empty object", got, ok)
	}

	rendered, err := helm(t, append(productionArgs(), "--set", "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].key=topology.kubernetes.io/zone", "--set", "affinity.nodeAffinity.requiredDuringSchedulingIgnoredDuringExecution.nodeSelectorTerms[0].matchExpressions[0].operator=Exists")...)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rendered, "affinity:\n        nodeAffinity:") || !strings.Contains(rendered, "key: topology.kubernetes.io/zone") {
		t.Fatal("deployment did not render the configured Kubernetes pod scheduling affinity")
	}
	for _, forbiddenKind := range []string{"Gateway", "HTTPRoute", "GRPCRoute", "BackendTrafficPolicy"} {
		if strings.Contains(rendered, "kind: "+forbiddenKind) {
			t.Fatalf("pod scheduling affinity rendered forbidden platform-owned %s", forbiddenKind)
		}
	}
}

func TestMecak8sHelmChart_ChartOwnedAnnotationsCannotBeOverridden(t *testing.T) {
	base := []string{"template", "production", ".", "--set", "image.tag=v0.0.0", "--set", "redis.endpoint=redis.example.internal:6380", "--set", "redis.credentialsSecret=redis-credentials", "--set", "guardrails.fromSettings=true"}
	for _, tc := range []struct {
		name string
		set  string
		want string
	}{
		{"edge", "security.tlsTerminatedUpstream=true,oidc.enabled=true,oidc.issuer=https://idp.example.com,oidc.audience=mecatl,podAnnotations.example\\.com/kept=value,podAnnotations.mecatl\\.stacklok\\.com/tls-terminated-upstream=false,podAnnotations.mecatl\\.stacklok\\.com/unsafe-real-provider=false", "mecatl.stacklok.com/tls-terminated-upstream"},
		{"edge re-encryption", "security.tlsTerminatedUpstream=true,tls.enabled=true,tls.secretName=mecak8s-tls,oidc.enabled=true,oidc.issuer=https://idp.example.com,oidc.audience=mecatl,podAnnotations.example\\.com/kept=value,podAnnotations.mecatl\\.stacklok\\.com/tls-terminated-upstream=false", "mecatl.stacklok.com/tls-terminated-upstream"},
		{"unsafe", "security.allowUnsafeRealProvider=true,podAnnotations.example\\.com/kept=value,podAnnotations.mecatl\\.stacklok\\.com/tls-terminated-upstream=true,podAnnotations.mecatl\\.stacklok\\.com/unsafe-real-provider=false", "mecatl.stacklok.com/unsafe-real-provider"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helm(t, append(base, "--set", tc.set)...)
			if err != nil {
				t.Fatal(err)
			}
			annotations := deploymentFromRender(t, rendered).Spec.Template.Annotations
			if annotations[tc.want] != "true" || annotations["example.com/kept"] != "value" || annotations["checksum/mcp-profile"] == "" || len(annotations) != 3 {
				t.Fatalf("chart-owned annotations = %#v", annotations)
			}
		})
	}
}

func TestMecak8sHelmChart_RuntimeArgsAreOptIn(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render defaults: %v", err)
	}
	for _, absent := range []string{"--default-provider=", "--model=", "--max-run-tokens=", "--max-team-tokens="} {
		if strings.Contains(rendered, absent) {
			t.Fatalf("default render unexpectedly contains %q", absent)
		}
	}

	args := append(secureProductionArgs(), "--set", "defaultProvider=openrouter,model=anthropic/claude-sonnet-4-6,maxRunTokens=1000,maxTeamTokens=4000")
	rendered, err = helm(t, args...)
	if err != nil {
		t.Fatalf("render runtime selections: %v", err)
	}
	for _, want := range []string{"--default-provider=openrouter", "--model=anthropic/claude-sonnet-4-6", "--max-run-tokens=1000", "--max-team-tokens=4000"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("runtime render missing %q", want)
		}
	}
}

func TestMecak8sHelmChart_LearningStore(t *testing.T) {
	base := productionArgs()
	rendered, err := helm(t, base...)
	if err != nil {
		t.Fatalf("render defaults: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	for _, forbidden := range []string{"--learning-store-url=", "--driver-tls", "MECATL_DRIVER_AUTH_TOKEN", "learning-store-ca", "learning-store-mtls"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("default render unexpectedly contains %q", forbidden)
		}
	}
	if env := workloadEnv(container); len(env) != 0 {
		t.Fatalf("default learning store environment = %#v, want none", env)
	}

	for _, tc := range []struct {
		name    string
		set     string
		wantTLS bool
	}{
		{
			name:    "secure in-cluster anonymous",
			set:     "learning.store.endpoint=learning-driver.default.svc.cluster.local:8443,learning.store.tls.enabled=true",
			wantTLS: true,
		},
		{
			name: "plaintext anonymous",
			set:  "learning.store.endpoint=learning-driver.default.svc.cluster.local:8443",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(append([]string{}, base...), "--set", tc.set)
			rendered, err := helm(t, args...)
			if err != nil {
				t.Fatalf("render anonymous learning store: %v", err)
			}
			container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
			if !slices.Contains(container.Args, "--learning-store-url=learning-driver.default.svc.cluster.local:8443") {
				t.Fatalf("anonymous learning store URL missing from args: %q", container.Args)
			}
			if got := slices.Contains(container.Args, "--driver-tls"); got != tc.wantTLS {
				t.Fatalf("anonymous learning store --driver-tls = %t, want %t: %q", got, tc.wantTLS, container.Args)
			}
			if env := workloadEnv(container); len(env) != 0 || strings.Contains(rendered, "MECATL_DRIVER_AUTH_TOKEN") {
				t.Fatalf("anonymous learning store environment = %#v, want no driver token", env)
			}
		})
	}

	secure := append([]string{}, base...)
	secure = append(secure, "--set", strings.Join([]string{
		"learning.store.endpoint=driver.example.internal:8443",
		"learning.store.tokenSecret=learning-driver-credentials",
		"learning.store.tokenKey=bearer-token",
		"learning.store.tls.enabled=true",
		"learning.store.tls.caSecret=learning-driver-ca",
		"learning.store.tls.caKey=ca.pem",
		"learning.store.tls.mtlsSecret=learning-driver-client",
		"learning.store.tls.certKey=client.crt",
		"learning.store.tls.keyKey=client.key",
	}, ","))
	rendered, err = helm(t, secure...)
	if err != nil {
		t.Fatalf("render secure learning store: %v", err)
	}
	deployment = deploymentFromRender(t, rendered)
	container = deployment.Spec.Template.Spec.Containers[0]
	for _, want := range []string{
		"--learning-store-url=driver.example.internal:8443",
		"--driver-tls",
		"--driver-tls-ca=/var/run/secrets/learning-store-ca/ca.pem",
		"--driver-tls-cert=/var/run/secrets/learning-store-mtls/client.crt",
		"--driver-tls-key=/var/run/secrets/learning-store-mtls/client.key",
	} {
		if !slices.Contains(container.Args, want) {
			t.Fatalf("secure learning store args missing %q: %q", want, container.Args)
		}
	}
	if slices.ContainsFunc(container.Args, func(arg string) bool { return strings.HasPrefix(arg, "--driver-auth-token") }) {
		t.Fatalf("driver token was rendered as an argument: %q", container.Args)
	}
	env := workloadEnv(container)
	if len(env) != 1 || env[0].Name != "MECATL_DRIVER_AUTH_TOKEN" || env[0].Value != "" || env[0].ValueFrom == nil || env[0].ValueFrom.SecretKeyRef == nil || env[0].ValueFrom.SecretKeyRef.Name != "learning-driver-credentials" || env[0].ValueFrom.SecretKeyRef.Key != "bearer-token" {
		t.Fatalf("learning driver environment = %#v", env)
	}
	for _, name := range []string{"learning-store-ca", "learning-store-mtls"} {
		if !slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool { return mount.Name == name && mount.ReadOnly }) {
			t.Fatalf("learning TLS volume %q is not mounted read-only: %#v", name, container.VolumeMounts)
		}
	}
	for _, forbidden := range []string{"unrenderable-token-value", "value: bearer-token", "--driver-auth-token="} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("render disclosed a driver token value via %q", forbidden)
		}
	}

	invalid := [][]string{
		{"learning.store.endpoint=driver.example.internal:8443", "learning.store.tokenSecret=learning-driver-credentials"},
		{"learning.store.endpoint=driver.example.internal:8443", "learning.store.tokenKey=bearer-token"},
		{"learning.store.endpoint=driver.example.internal:8443", "learning.store.tokenSecret=learning-driver-credentials", "learning.store.tokenKey=bearer-token", "learning.store.tls.enabled=true", "learning.store.tls.caSecret=learning-driver-ca"},
		{"learning.store.endpoint=driver.example.internal:8443", "learning.store.tokenSecret=learning-driver-credentials", "learning.store.tokenKey=bearer-token", "learning.store.tls.caSecret=learning-driver-ca", "learning.store.tls.caKey=ca.pem"},
		{"learning.store.endpoint=driver.example.internal:8443", "learning.store.tokenSecret=learning-driver-credentials", "learning.store.tokenKey=bearer-token", "learning.store.tls.enabled=true", "learning.store.tls.mtlsSecret=learning-driver-client", "learning.store.tls.certKey=client.crt"},
		{"learning.store.endpoint=driver.example.internal:8443", "learning.store.tokenSecret=learning-driver-credentials", "learning.store.tokenKey=bearer-token"},
	}
	for _, set := range invalid {
		args := append(append([]string{}, base...), "--set", strings.Join(set, ","))
		if _, err := helm(t, args...); err == nil {
			t.Fatalf("schema accepted invalid learning store values %q", set)
		}
		args = append(append([]string{}, base...), "--skip-schema-validation", "--set", strings.Join(set, ","))
		if _, err := helm(t, args...); err == nil {
			t.Fatalf("helper accepted invalid learning store values %q", set)
		}
	}
	oidc := append(secureProductionArgs(), "--set", "learning.store.endpoint=driver.example.internal:8443,learning.store.tokenSecret=learning-driver-credentials,learning.store.tokenKey=bearer-token,learning.store.tls.enabled=true")
	if _, err := helm(t, oidc...); err == nil {
		t.Fatal("schema accepted OIDC with a learning store")
	}
	oidc = append(secureProductionArgs(), "--skip-schema-validation", "--set", "learning.store.endpoint=driver.example.internal:8443,learning.store.tokenSecret=learning-driver-credentials,learning.store.tokenKey=bearer-token,learning.store.tls.enabled=true")
	if _, err := helm(t, oidc...); err == nil {
		t.Fatal("helper accepted OIDC with a learning store")
	}
}

func TestMecak8sHelmChart_OpaqueModelArgumentIsYAMLSafe(t *testing.T) {
	model := "vendor/model: tier #stable"
	args := append(secureProductionArgs(), "--set", "defaultProvider=openrouter", "--set-string", "model="+model)
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render opaque model: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	if got := deployment.Spec.Template.Spec.Containers[0].Args; !slices.Contains(got, "--model="+model) || !slices.Contains(got, "--default-provider=openrouter") {
		t.Fatalf("decoded args lost opaque values: %q", got)
	}
}

func TestMecak8sHelmChart_ValueDerivedArgumentsAreYAMLSafe(t *testing.T) {
	audience := "api:agents # primary"
	workspace := "/workspaces/team: alpha #1"
	args := append(secureProductionArgs(),
		"--set-string", "oidc.audience="+audience,
		"--set-string", "workspace="+workspace,
	)
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render opaque arguments: %v", err)
	}
	got := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
	for _, want := range []string{"--oidc-audience=" + audience, "--workspace=" + workspace} {
		if !slices.Contains(got, want) {
			t.Fatalf("decoded args lost %q: %q", want, got)
		}
	}
}

func TestMecak8sHelmChart_DeployCheckProductionFixtureRuntimeAndSpread(t *testing.T) {
	// Match task deploy:check exactly: no explicit release name is supplied.
	rendered, err := helm(t, "template", ".", "-f", "ci/production-values.yaml")
	if err != nil {
		t.Fatalf("render production fixture: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	wantArgs := []string{
		"--grpc-addr=0.0.0.0:8080",
		"--http-addr=0.0.0.0:8081",
		"--drain-addr=0.0.0.0:8082",
		"--redis-url=redis.example.internal:6379",
		"--redis-follow-pool-size=32",
		"--redis-max-followers=32",
		"--session-lease-k8s-namespace=default",
		"--headless=true",
		"--permission-mode=auto",
		"--guardrails-model=anthropic/claude-haiku-4-5",
		"--default-provider=openrouter",
		"--model=anthropic/claude-sonnet-4-6",
		"--max-run-tokens=200000",
		"--max-team-tokens=800000",
		"--redis-tls-ca=/var/run/secrets/redis/ca.pem",
		"--oidc-issuer=https://idp.example.com",
		"--oidc-audience=mecatl",
		"--oidc-max-jwks-staleness=1h",
		"--tls-cert=/var/run/secrets/tls/tls.crt",
		"--tls-key=/var/run/secrets/tls/tls.key",
		"--permission-config=/etc/mecatl-mcp/settings.yaml",
	}
	if got := deployment.Spec.Template.Spec.Containers[0].Args; !reflect.DeepEqual(got, wantArgs) {
		t.Fatalf("production args = %#v, want %#v", got, wantArgs)
	}
	constraints := deployment.Spec.Template.Spec.TopologySpreadConstraints
	if len(constraints) != 1 {
		t.Fatalf("topology spread constraints = %d, want 1", len(constraints))
	}
	constraint := constraints[0]
	if constraint.MaxSkew != 1 || constraint.TopologyKey != "kubernetes.io/hostname" || constraint.WhenUnsatisfiable != "DoNotSchedule" {
		t.Fatalf("unexpected production topology spread: %+v", constraint)
	}
	wantLabels := map[string]string{
		"app.kubernetes.io/name":      "mecak8s",
		"app.kubernetes.io/instance":  "release-name",
		"app.kubernetes.io/component": "agent",
	}
	if constraint.LabelSelector == nil || !reflect.DeepEqual(constraint.LabelSelector.MatchLabels, wantLabels) {
		t.Fatalf("spread selector = %#v, want %#v", constraint.LabelSelector, wantLabels)
	}
	for key, value := range constraint.LabelSelector.MatchLabels {
		if deployment.Spec.Template.Labels[key] != value {
			t.Fatalf("spread selector %s=%s does not match pod labels %#v", key, value, deployment.Spec.Template.Labels)
		}
	}
}

func TestMecak8sHelmChart_ProductionFixturesReferenceProviderCredential(t *testing.T) {
	for _, fixture := range []string{"ci/production-values.yaml", "ci/production-oidc-values.yaml", "ci/production-edge-tls-values.yaml"} {
		t.Run(fixture, func(t *testing.T) {
			rendered, err := helm(t, "template", ".", "-f", fixture)
			if err != nil {
				t.Fatalf("render production fixture: %v", err)
			}
			container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
			if !slices.Contains(container.Args, "--default-provider=openrouter") || !slices.Contains(container.Args, "--model=anthropic/claude-sonnet-4-6") {
				t.Fatalf("production provider selection = %q", container.Args)
			}
			env := workloadEnv(container)
			if len(env) != 1 {
				t.Fatalf("provider environment = %#v, want one SecretKeyRef", env)
			}
			providerEnv := env[0]
			if providerEnv.Name != "OPENROUTER_API_KEY" || providerEnv.ValueFrom == nil || providerEnv.ValueFrom.SecretKeyRef == nil || providerEnv.ValueFrom.SecretKeyRef.Name != "provider-credentials" || providerEnv.ValueFrom.SecretKeyRef.Key != "openrouter-api-key" {
				t.Fatalf("provider environment = %#v", providerEnv)
			}
		})
	}
}

// providerSecurityCase is one point in the real-provider gate's input space. The gate is
// enforced twice and independently — values.schema.json and the
// mecak8s.validateProviderSecurity helper — so both enforcement tests iterate THIS table
// against THIS oracle. Keeping the rule in one place is the point: a divergence between
// the two enforcement paths must fail as a disagreement with the shared oracle, never be
// papered over by editing one test's private copy of the rule.
type providerSecurityCase struct {
	serviceType                   string
	mock, unsafe, tls, edge, oidc bool
}

func (c providerSecurityCase) name() string {
	return fmt.Sprintf("service=%s/mock=%t/unsafe=%t/tls=%t/edge=%t/oidc=%t", c.serviceType, c.mock, c.unsafe, c.tls, c.edge, c.oidc)
}

// wantAccepted is the provider-security gate: a mock provider or the explicit unsafe bypass is
// always accepted; a secure real provider needs OIDC plus either in-pod TLS or an
// upstream-TLS attestation on a ClusterIP-only h2c backend. The upstream attestation is
// meaningless without a real provider, so mockProvider=true rejects it outright rather
// than accepting a value it would silently ignore.
func (c providerSecurityCase) wantAccepted() bool {
	if c.mock {
		return !c.edge
	}
	return c.unsafe || (c.oidc && (c.tls || (c.edge && c.serviceType == "ClusterIP")))
}

func providerSecurityCases() []providerSecurityCase {
	var cases []providerSecurityCase
	for _, serviceType := range []string{"ClusterIP", "NodePort", "LoadBalancer"} {
		for _, mock := range []bool{false, true} {
			for _, unsafe := range []bool{false, true} {
				for _, tls := range []bool{false, true} {
					for _, edge := range []bool{false, true} {
						for _, oidc := range []bool{false, true} {
							cases = append(cases, providerSecurityCase{serviceType, mock, unsafe, tls, edge, oidc})
						}
					}
				}
			}
		}
	}
	return cases
}

func TestMecak8sValuesSchemaIndependentlyEnforcesProviderSecurity(t *testing.T) {
	schemaJSON, err := os.ReadFile("values.schema.json")
	if err != nil {
		t.Fatal(err)
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(schemaJSON, &schema); err != nil {
		t.Fatal(err)
	}
	resolved, err := schema.Resolve(nil)
	if err != nil {
		t.Fatal(err)
	}
	valuesYAML, err := os.ReadFile("values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	valuesJSON, err := yaml.YAMLToJSON(valuesYAML)
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range providerSecurityCases() {
		t.Run(tc.name(), func(t *testing.T) {
			var values map[string]any
			if err := json.Unmarshal(valuesJSON, &values); err != nil {
				t.Fatal(err)
			}
			values["mockProvider"] = tc.mock
			values["security"].(map[string]any)["allowUnsafeRealProvider"] = tc.unsafe
			values["security"].(map[string]any)["tlsTerminatedUpstream"] = tc.edge
			values["tls"].(map[string]any)["enabled"] = tc.tls
			values["oidc"].(map[string]any)["enabled"] = tc.oidc
			values["service"].(map[string]any)["type"] = tc.serviceType
			if err := resolved.Validate(values); (err == nil) != tc.wantAccepted() {
				t.Fatalf("schema acceptance = %t, want %t: %v", err == nil, tc.wantAccepted(), err)
			}
		})
	}

	var legacyPodTLS map[string]any
	if err := json.Unmarshal(valuesJSON, &legacyPodTLS); err != nil {
		t.Fatal(err)
	}
	legacyPodTLS["mockProvider"] = false
	delete(legacyPodTLS["security"].(map[string]any), "tlsTerminatedUpstream")
	legacyPodTLS["tls"].(map[string]any)["enabled"] = true
	legacyPodTLS["tls"].(map[string]any)["secretName"] = "mecak8s-tls"
	legacyPodTLS["oidc"].(map[string]any)["enabled"] = true
	if err := resolved.Validate(legacyPodTLS); err != nil {
		t.Fatalf("schema rejected chart-0.2-shaped pod TLS + OIDC values: %v", err)
	}
}

func TestMecak8sHelmHelperMatchesProviderSecuritySchema(t *testing.T) {
	chart := t.TempDir()
	if err := os.CopyFS(chart, os.DirFS(".")); err != nil {
		t.Fatalf("copy chart without schema: %v", err)
	}
	if err := os.Remove(filepath.Join(chart, "values.schema.json")); err != nil {
		t.Fatalf("remove chart schema: %v", err)
	}
	base := []string{"template", "production", chart, "--set", "image.tag=v0.0.0", "--set", "redis.endpoint=redis.example.internal:6380", "--set", "redis.credentialsSecret=redis-credentials", "--set", "guardrails.fromSettings=true"}
	for _, tc := range providerSecurityCases() {
		t.Run(tc.name(), func(t *testing.T) {
			args := append([]string{}, base...)
			args = append(args, "--set", fmt.Sprintf("mockProvider=%t,security.allowUnsafeRealProvider=%t,security.tlsTerminatedUpstream=%t,tls.enabled=%t,oidc.enabled=%t,service.type=%s", tc.mock, tc.unsafe, tc.edge, tc.tls, tc.oidc, tc.serviceType))
			if tc.tls {
				args = append(args, "--set", "tls.secretName=mecak8s-tls")
			}
			if tc.oidc {
				args = append(args, "--set", "oidc.issuer=https://idp.example.com,oidc.audience=mecatl")
			}
			_, err := helm(t, args...)
			if (err == nil) != tc.wantAccepted() {
				t.Fatalf("helper acceptance = %t, want %t: %v", err == nil, tc.wantAccepted(), err)
			}
		})
	}
}

func TestMecak8sHelmChart_KindFixtureNodePortsAndProductionClusterIP(t *testing.T) {
	fixture, err := helm(t, kindFixtureArgs()...)
	if err != nil {
		t.Fatalf("render Kind fixture overlay: %v", err)
	}
	assertFixtureServiceNodePorts(t, fixture)
	keycloakFixture, err := helm(t, kindKeycloakFixtureArgs()...)
	if err != nil {
		t.Fatalf("render Kind Keycloak fixture overlays in Taskfile order: %v", err)
	}
	assertFixtureServiceNodePorts(t, keycloakFixture)
	bare, err := helm(t, "template", "kind", ".", "-f", "values-kind.yaml")
	if err != nil {
		t.Fatalf("render bare Kind profile: %v", err)
	}
	if !strings.Contains(bare, "type: ClusterIP") || strings.Contains(bare, "nodePort:") {
		t.Fatal("shared Kind values must remain ClusterIP without NodePorts")
	}
}

func TestMecak8sHelmChart_Scenario1_ProductionValuesRequireExternalRedis(t *testing.T) {
	if _, err := helm(t, "template", "production", "."); err == nil {
		t.Fatal("production defaults rendered without external Redis inputs")
	}
	args := productionArgs()
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	if strings.Contains(rendered, "kind: StatefulSet") || strings.Contains(rendered, "name: redis\n") {
		t.Fatal("production render created local Redis")
	}
	if !strings.Contains(rendered, "secretName: redis-credentials") || !strings.Contains(rendered, "redis.example.internal:6380") {
		t.Fatal("production render did not reference external Redis credentials and endpoint")
	}
	args = append(productionArgs(), "--set", "image.digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", "--set", "image.tag=")
	rendered, err = helm(t, args...)
	if err != nil {
		t.Fatalf("render production digest image: %v", err)
	}
	if !strings.Contains(rendered, "@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef") {
		t.Fatal("production render did not use the configured digest image")
	}
	args = append(productionArgs(), "--set", "image.digest=,image.tag=")
	rendered, err = helm(t, args...)
	if err != nil {
		t.Fatalf("render chart-version image: %v", err)
	}
	chartYAML, err := os.ReadFile("Chart.yaml")
	if err != nil {
		t.Fatalf("read Chart.yaml: %v", err)
	}
	var chart struct {
		Version string `yaml:"version"`
	}
	if err := yaml.Unmarshal(chartYAML, &chart); err != nil {
		t.Fatalf("parse Chart.yaml: %v", err)
	}
	wantImage := "ghcr.io/stacklok/mecatl/mecak8s:v" + chart.Version
	if !strings.Contains(rendered, wantImage) {
		t.Fatalf("production render did not default the image tag to %q from Chart.yaml", wantImage)
	}
	args = append(productionArgs(), "--set", "image.digest=sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
	if _, err := helm(t, args...); err == nil {
		t.Fatal("production render accepted both an image tag and digest")
	}
}

func TestMecak8sHelmChart_SecureRedisModes(t *testing.T) {
	base := productionArgs()
	for _, tc := range []struct {
		name      string
		set       []string
		want      []string
		forbidden []string
	}{
		{"private CA only", nil, []string{"--redis-tls-ca=/var/run/secrets/redis/ca.pem"}, []string{"--redis-username-file", "--redis-password-file", "--redis-tls\n"}},
		{"password default ACL", []string{"redis.passwordKey=password"}, []string{"--redis-password-file=/var/run/secrets/redis/password", "--redis-tls-ca=/var/run/secrets/redis/ca.pem"}, []string{"--redis-username-file"}},
		{"username and password ACL", []string{"redis.usernameKey=username", "redis.passwordKey=password"}, []string{"--redis-username-file=/var/run/secrets/redis/username", "--redis-password-file=/var/run/secrets/redis/password"}, nil},
		// An empty caKey selects system-trust TLS: no CA path, no mounted Secret.
		{"system trust, no ACL", []string{"redis.caKey="}, []string{"--redis-tls"}, []string{"--redis-tls-ca", "redis-credentials", "/var/run/secrets/redis"}},
		{"system trust with ACL", []string{"redis.caKey=", "redis.passwordKey=password"}, []string{"--redis-tls", "--redis-password-file=/var/run/secrets/redis/password", "secretName: redis-credentials"}, []string{"--redis-tls-ca"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append([]string{}, base...)
			if len(tc.set) > 0 {
				args = append(args, "--set", strings.Join(tc.set, ","))
			}
			rendered, err := helm(t, args...)
			if err != nil {
				t.Fatalf("render: %v", err)
			}
			for _, want := range tc.want {
				if !strings.Contains(rendered, want) {
					t.Fatalf("render missing %q", want)
				}
			}
			for _, forbidden := range tc.forbidden {
				if strings.Contains(rendered, forbidden) {
					t.Fatalf("render unexpectedly contains %q", forbidden)
				}
			}
			if strings.Contains(rendered, "password: ") {
				t.Fatal("rendered Secret content")
			}
		})
	}

	if _, err := helm(t, append(base, "--set", "redis.clientCertKey=client.pem")...); err == nil {
		t.Fatal("render accepted a removed mTLS value (client-certificate support was removed)")
	}
	if _, err := helm(t, append(base, "--set", "redis.usernameKey=username")...); err == nil {
		t.Fatal("render accepted a username without a password key")
	}
	// A configured Secret key with no Secret to read it from must fail closed.
	if _, err := helm(t, append(base, "--set", "redis.credentialsSecret=")...); err == nil {
		t.Fatal("render accepted a CA key with no credentialsSecret")
	}
	for _, missing := range []string{"redis.endpoint="} {
		args := append(append([]string{}, base...), "--set", missing)
		if _, err := helm(t, args...); err == nil {
			t.Fatalf("render accepted missing production field %q", missing)
		}
	}

	// System-trust TLS without ACL credentials needs no Secret at all.
	publicTLS := []string{"template", "production", ".", "--set", "image.tag=v0.0.0", "--set", "redis.endpoint=redis.example.internal:6380", "--set", "redis.caKey=", "--set", "security.allowUnsafeRealProvider=true", "--set", "guardrails.fromSettings=true"}
	rendered, err := helm(t, publicTLS...)
	if err != nil {
		t.Fatalf("render system-trust TLS without Secret: %v", err)
	}
	for _, forbidden := range []string{"redis-credentials", "/var/run/secrets/redis", "secretName:"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("system-trust TLS without ACL unexpectedly references %q", forbidden)
		}
	}
}

func TestMecak8sHelmChart_Scenario1_KindProfileIsExplicitlyLocal(t *testing.T) {
	rendered, err := helm(t, "template", "kind", ".", "-f", "values-kind.yaml")
	if err != nil {
		t.Fatalf("render Kind profile: %v", err)
	}
	for _, want := range []string{"kind: StatefulSet", "name: redis", "image: ko.local/mecak8s:dev", "--redis-url=redis:6379"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Kind render missing %q", want)
		}
	}
	if strings.Contains(rendered, "toolhive.stacklok.dev") || strings.Contains(rendered, "VirtualMCPServer") {
		t.Fatal("Kind render includes ToolHive resources")
	}
	for _, forbidden := range []string{"redis-credentials", "--redis-password-file", "--redis-tls-ca", "--redis-username-file", "--redis-tls\n"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("Kind render includes secure Redis material %q", forbidden)
		}
	}
}

func TestMecak8sHelmChart_ExternalRedisProjectsExactSecretKeys(t *testing.T) {
	args := productionArgs()
	args = append(args, "--set", "redis.usernameKey=user,redis.passwordKey=pass")
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	if !strings.Contains(rendered, "defaultMode: 0440") {
		t.Fatal("external Redis Secret volume is not mode 0440")
	}
	for _, item := range []string{
		`- {key: "ca.pem", path: "ca.pem"}`,
		`- {key: "user", path: "user"}`,
		`- {key: "pass", path: "pass"}`,
	} {
		if !strings.Contains(rendered, item) {
			t.Fatalf("external Redis Secret projection missing %q", item)
		}
	}
	if strings.Contains(rendered, `key: "unused"`) {
		t.Fatal("external Redis Secret projection contains an unconfigured key")
	}
}

func TestMecak8sHelmChart_LocalPlaintextIsExplicitAndExternalIsTLSOnly(t *testing.T) {
	local, err := helm(t, "template", "kind", ".", "-f", "values-kind.yaml")
	if err != nil {
		t.Fatalf("render Kind profile: %v", err)
	}
	if !strings.Contains(local, "--redis-allow-plaintext") {
		t.Fatal("local Kind profile does not explicitly opt in to plaintext Redis")
	}
	for _, forbidden := range []string{"--redis-tls-ca", "redis-credentials"} {
		if strings.Contains(local, forbidden) {
			t.Fatalf("local Kind profile contains external Redis material %q", forbidden)
		}
	}

	external, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	if strings.Contains(external, "--redis-allow-plaintext") {
		t.Fatal("external Redis profile enables plaintext")
	}
}

// The endpoint must carry an explicit numeric port: it becomes --redis-url, and
// the TLS ServerName is derived from that host:port.
func TestMecak8sHelmChart_ExternalEndpointRequiresNumericPort(t *testing.T) {
	for _, endpoint := range []string{"redis.example.internal", "redis.example.internal:tls"} {
		t.Run(endpoint, func(t *testing.T) {
			args := append([]string{}, productionArgs()...)
			args = append(args, "--set", "redis.endpoint="+endpoint)
			if _, err := helm(t, args...); err == nil {
				t.Fatalf("render accepted invalid endpoint %q", endpoint)
			}
		})
	}
}

func TestMecak8sHelmChart_ReplicaCountControlsDisruptionBudget(t *testing.T) {
	for _, tc := range []struct {
		name               string
		replicaCount       string
		extraArgs          []string
		wantPDB            bool
		wantMaxUnavailable string
	}{
		{name: "single replica", replicaCount: "1", wantPDB: false},
		{name: "two replicas", replicaCount: "2", wantPDB: true, wantMaxUnavailable: "1"},
		{name: "three replicas", replicaCount: "3", wantPDB: true, wantMaxUnavailable: "1"},
		{name: "disabled", replicaCount: "3", extraArgs: []string{"--set", "podDisruptionBudget.enabled=false"}, wantPDB: false},
		{name: "percentage override", replicaCount: "4", extraArgs: []string{"--set-string", "podDisruptionBudget.maxUnavailable=25%"}, wantPDB: true, wantMaxUnavailable: "25%"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(productionArgs(), "--set", "replicaCount="+tc.replicaCount)
			args = append(args, tc.extraArgs...)
			rendered, err := helm(t, args...)
			if err != nil {
				t.Fatalf("render replica count %s: %v", tc.replicaCount, err)
			}
			deployment := deploymentFromRender(t, rendered)
			if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != int32(mustParseInt(t, tc.replicaCount)) {
				t.Fatalf("Deployment replicas = %v, want %s", deployment.Spec.Replicas, tc.replicaCount)
			}
			pdb := pdbFromRender(t, rendered)
			if (pdb != nil) != tc.wantPDB {
				t.Fatalf("PDB present = %t, want %t", pdb != nil, tc.wantPDB)
			}
			if pdb == nil {
				return
			}
			if pdb.Spec.MinAvailable != nil {
				t.Fatalf("PDB minAvailable = %v, want nil", pdb.Spec.MinAvailable)
			}
			if pdb.Spec.MaxUnavailable == nil || pdb.Spec.MaxUnavailable.String() != tc.wantMaxUnavailable {
				t.Fatalf("PDB maxUnavailable = %v, want %q", pdb.Spec.MaxUnavailable, tc.wantMaxUnavailable)
			}
			if !reflect.DeepEqual(pdb.Spec.Selector, deployment.Spec.Selector) {
				t.Fatalf("PDB selector = %#v, Deployment selector = %#v", pdb.Spec.Selector, deployment.Spec.Selector)
			}
		})
	}
}

func TestMecak8sHelmChart_DefaultSoftHostnameSpread(t *testing.T) {
	for _, replicas := range []string{"1", "2", "4"} {
		t.Run(replicas+" replicas", func(t *testing.T) {
			args := append(productionArgs(), "--set", "replicaCount="+replicas)
			rendered, err := helm(t, args...)
			if err != nil {
				t.Fatalf("render replica count %s: %v", replicas, err)
			}
			deployment := deploymentFromRender(t, rendered)
			constraints := deployment.Spec.Template.Spec.TopologySpreadConstraints
			if len(constraints) != 1 {
				t.Fatalf("topology spread constraints = %d, want 1", len(constraints))
			}
			constraint := constraints[0]
			if constraint.MaxSkew != 1 || constraint.TopologyKey != "kubernetes.io/hostname" || constraint.WhenUnsatisfiable != "ScheduleAnyway" {
				t.Fatalf("default topology spread = %+v, want soft hostname spread", constraint)
			}
			if constraint.LabelSelector == nil || !reflect.DeepEqual(constraint.LabelSelector.MatchLabels, deployment.Spec.Selector.MatchLabels) {
				t.Fatalf("spread selector = %#v, want Deployment selector %#v", constraint.LabelSelector, deployment.Spec.Selector)
			}
		})
	}
}

func mustParseInt(t *testing.T, value string) int {
	t.Helper()
	var parsed int
	if _, err := fmt.Sscan(value, &parsed); err != nil {
		t.Fatal(err)
	}
	return parsed
}

func TestInvariant_mecak8s_storage_free_restricted_workload(t *testing.T) {
	args := productionArgs()
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	for _, want := range []string{
		"runAsNonRoot: true", "readOnlyRootFilesystem: true", "drop: [\"ALL\"]", "type: RuntimeDefault",
		"requests:", "limits:", "readinessProbe:", "livenessProbe:", "path: /readyz", "path: /healthz",
		"emptyDir:", "kind: PodDisruptionBudget", "maxUnavailable: 0",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("agent workload missing %q", want)
		}
	}
	if strings.Contains(rendered, "kind: PersistentVolumeClaim") || strings.Contains(rendered, "volumeClaimTemplates:") || strings.Contains(rendered, "--store-dir") {
		t.Fatal("agent render contains durable local state")
	}
}

func TestMecak8sHelmChart_Scenario1_LeastPrivilegeLease(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	for _, want := range []string{
		"kind: Role", "apiGroups: [\"coordination.k8s.io\"]", "resources: [\"leases\"]", "verbs: [\"get\", \"create\", \"update\", \"delete\"]",
		"kind: RoleBinding",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("least-privilege render missing %q", want)
		}
	}
	for _, forbidden := range []string{"\"list\"", "\"watch\"", "kind: ClusterRole"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("least-privilege render includes %q", forbidden)
		}
	}
}

// taskBlockRe matches a top-level Taskfile task header (2-space indent under
// `tasks:`, e.g. "  kind-setup:"). Not a full YAML parser — this Taskfile only
// nests task bodies one level deeper than their header.
var taskBlockRe = regexp.MustCompile(`(?m)^  ([a-zA-Z][a-zA-Z0-9_-]*):\s*$`)

// taskFileClosure splits a Taskfile's `tasks:` section into named blocks and
// returns the concatenated text of `roots` plus every task transitively
// reachable from them via `task: <name>` references.
func taskFileClosure(t *testing.T, text string, roots ...string) string {
	t.Helper()
	tasksIdx := strings.Index(text, "\ntasks:\n")
	if tasksIdx < 0 {
		t.Fatal("Taskfile has no tasks: section")
	}
	body := text[tasksIdx:]
	headers := taskBlockRe.FindAllStringSubmatchIndex(body, -1)
	blocks := make(map[string]string, len(headers))
	for i, h := range headers {
		name := body[h[2]:h[3]]
		end := len(body)
		if i+1 < len(headers) {
			end = headers[i+1][0]
		}
		blocks[name] = body[h[0]:end]
	}
	refRe := regexp.MustCompile(`task:\s*([a-zA-Z][a-zA-Z0-9_-]*)`)
	visited := map[string]bool{}
	var visit func(name string)
	visit = func(name string) {
		if visited[name] {
			return
		}
		block, ok := blocks[name]
		if !ok {
			t.Fatalf("Taskfile references unknown task %q", name)
		}
		visited[name] = true
		for _, m := range refRe.FindAllStringSubmatch(block, -1) {
			visit(m[1])
		}
	}
	for _, root := range roots {
		visit(root)
	}
	var out strings.Builder
	for _, name := range roots {
		out.WriteString(blocks[name])
	}
	for name, block := range blocks {
		if visited[name] && !slices.Contains(roots, name) {
			out.WriteString(block)
		}
	}
	return out.String()
}

func TestMecak8sHelmChart_Scenario1_KindLifecycleUsesNamedCluster(t *testing.T) {
	path := filepath.Join("..", "..", "mecak8s-kind", "Taskfile.yml")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// Scope the guard to the base disposable Kind lifecycle (bootstrap +
	// teardown) reachable from kind-setup/kind-destroy, not the whole file:
	// the vMCP integration phase (vmcp-setup -> toolhive-install) legitimately
	// installs ToolHive from an OCI registry, and lives in sibling tasks this
	// guard was never meant to cover.
	text := taskFileClosure(t, string(body), "kind-setup", "kind-destroy")
	for _, want := range []string{"reset-state:", "cluster-ready:", "--kubeconfig={{.KUBECONFIG}}", "--context={{.CONTEXT}}", "kind delete cluster --name={{.CLUSTER}}", "kind-destroy"} {
		if !strings.Contains(text, want) {
			t.Fatalf("lifecycle guard missing %q", want)
		}
	}
	for _, forbidden := range []string{"release-resolve", "toolhive-install", "api.github.com", "curl "} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("Phase-A lifecycle can contact ToolHive/GitHub through %q", forbidden)
		}
	}
}

func TestMecak8sHelmChart_OIDC_DisabledByDefault(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	for _, forbidden := range []string{"--oidc-issuer", "--oidc-audience", "--oidc-jwks-uri", "--oidc-ca-cert-file", "--oidc-allow-private-https-issuer", "kind: NetworkPolicy", "raw-driver"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("default render (oidc disabled) unexpectedly contains %q", forbidden)
		}
	}
}

func TestMecak8sHelmChart_OIDC_EnabledRendersArgs(t *testing.T) {
	base := append(productionArgs(), "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.com", "--set", "oidc.audience=mecatl")

	rendered, err := helm(t, base...)
	if err != nil {
		t.Fatalf("render oidc-enabled values: %v", err)
	}
	for _, want := range []string{"--oidc-issuer=https://idp.example.com", "--oidc-audience=mecatl", "--oidc-max-jwks-staleness=1h"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("oidc-enabled render missing %q", want)
		}
	}
	if strings.Contains(rendered, "--oidc-jwks-uri") {
		t.Fatal("oidc-enabled render without jwksURI unexpectedly set --oidc-jwks-uri")
	}

	withJWKS := append(append([]string{}, base...), "--set", "oidc.jwksURI=https://idp.example.com/certs")
	rendered, err = helm(t, withJWKS...)
	if err != nil {
		t.Fatalf("render oidc-enabled values with jwksURI: %v", err)
	}
	if !strings.Contains(rendered, "--oidc-jwks-uri=https://idp.example.com/certs") {
		t.Fatal("oidc-enabled render with jwksURI missing --oidc-jwks-uri")
	}
}

func TestMecak8sHelmChart_OIDC_EnabledWithoutAudienceFails(t *testing.T) {
	args := append(productionArgs(), "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.com")
	if _, err := helm(t, args...); err == nil {
		t.Fatal("render accepted oidc.enabled=true with no oidc.audience")
	}
}

func TestMecak8sHelmChart_OIDC_EnabledWithoutIssuerFails(t *testing.T) {
	args := append(productionArgs(), "--set", "oidc.enabled=true", "--set", "oidc.audience=mecatl")
	if _, err := helm(t, args...); err == nil {
		t.Fatal("render accepted oidc.enabled=true with no oidc.issuer")
	}
}
func TestMecak8sHelmChart_OIDC_PrivateHTTPSIssuer(t *testing.T) {
	base := append(productionArgs(), "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.internal", "--set", "oidc.audience=mecatl", "--set", "oidc.allowPrivateHTTPSIssuer=true", "--set", "oidc.caSecret=issuer-ca", "--set", "oidc.caKey=ca.pem")
	rendered, err := helm(t, base...)
	if err != nil {
		t.Fatalf("render private HTTPS issuer: %v", err)
	}
	for _, want := range []string{"--oidc-allow-private-https-issuer", "--oidc-ca-cert-file=/var/run/secrets/oidc-ca/ca.pem", "secretName: issuer-ca"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("private HTTPS issuer render missing %q", want)
		}
	}
	for _, forbidden := range []string{"--oidc-insecure-allow-private-issuer", "SSL_CERT_FILE"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("private HTTPS issuer render contains %q", forbidden)
		}
	}
	for _, set := range []string{"oidc.issuer=http://idp.example.internal", "oidc.caSecret=", "oidc.caKey=", "oidc.enabled=false"} {
		args := append(append([]string{}, base...), "--set", set)
		if _, err := helm(t, args...); err == nil {
			t.Fatalf("private HTTPS issuer render accepted %q", set)
		}
	}
}

func TestMecak8sHelmChart_ServerTLS(t *testing.T) {
	base := append(productionArgs(), "--set", "telemetry.installationID=123e4567-e89b-12d3-a456-426614174000")
	defaultRender, err := helm(t, base...)
	if err != nil {
		t.Fatalf("render default production values: %v", err)
	}
	falseRender, err := helm(t, append(append([]string{}, base...), "--set", "tls.enabled=false")...)
	if err != nil {
		t.Fatalf("render tls.enabled=false production values: %v", err)
	}
	// The chart-owned install id is a fresh uuidv4 on every client-side render
	// (lookup finds no cluster ConfigMap), so it differs between two otherwise
	// identical renders by design — mask it rather than comparing it.
	if maskInstallID(defaultRender) != maskInstallID(falseRender) {
		t.Fatal("tls.enabled=false changed the default production render")
	}
	for _, forbidden := range []string{"--tls-cert", "--tls-key", "/var/run/secrets/tls", "name: tls", "scheme: HTTPS"} {
		if strings.Contains(defaultRender, forbidden) {
			t.Fatalf("default production render unexpectedly contains %q", forbidden)
		}
	}
	for _, want := range []string{
		"startupProbe:\n            httpGet:\n              scheme: HTTP\n              path: /readyz\n              port: http",
		"readinessProbe:\n            httpGet:\n              scheme: HTTP\n              path: /readyz\n              port: http",
		"livenessProbe:\n            httpGet:\n              scheme: HTTP\n              path: /healthz\n              port: http",
		"preStop:\n              httpGet:\n                scheme: HTTP\n                path: /drain\n                port: drain",
	} {
		if !strings.Contains(defaultRender, want) {
			t.Fatalf("default production render missing HTTP endpoint block %q", want)
		}
	}
	deployment := deploymentFromRender(t, defaultRender)
	container := deployment.Spec.Template.Spec.Containers[0]
	if !slices.Contains(container.Args, "--drain-addr=0.0.0.0:8082") {
		t.Fatalf("drain listener arg missing: %q", container.Args)
	}
	if !slices.ContainsFunc(container.Ports, func(port corev1.ContainerPort) bool {
		return port.Name == "drain" && port.ContainerPort == 8082
	}) {
		t.Fatalf("drain container port missing: %#v", container.Ports)
	}
	defaultService := serviceFromRender(t, defaultRender)
	wantServicePorts := map[string]struct {
		port       int32
		targetPort string
	}{
		"grpc": {port: 8080, targetPort: "grpc"},
		"http": {port: 8081, targetPort: "http"},
	}
	if len(defaultService.Spec.Ports) != len(wantServicePorts) {
		t.Fatalf("Service ports = %#v, want exactly grpc and http", defaultService.Spec.Ports)
	}
	for _, port := range defaultService.Spec.Ports {
		want, ok := wantServicePorts[port.Name]
		if !ok || port.Port != want.port || port.TargetPort.String() != want.targetPort {
			t.Fatalf("Service port = %#v, want mappings %#v", port, wantServicePorts)
		}
	}

	fixtureArgs := []string{"template", "production", ".", "-f", "ci/production-tls-values.yaml"}
	rendered, err := helm(t, fixtureArgs...)
	if err != nil {
		t.Fatalf("render TLS production fixture: %v", err)
	}
	for _, want := range []string{
		"--tls-cert=/var/run/secrets/tls/tls.crt",
		"--tls-key=/var/run/secrets/tls/tls.key",
		"- {name: tls, mountPath: /var/run/secrets/tls, readOnly: true}",
		"- name: tls\n          secret:\n            secretName: mecak8s-tls\n            defaultMode: 0440\n            items:\n              - {key: \"tls.crt\", path: \"tls.crt\"}\n              - {key: \"tls.key\", path: \"tls.key\"}",
		"startupProbe:\n            httpGet:\n              scheme: HTTPS\n              path: /readyz\n              port: http",
		"readinessProbe:\n            httpGet:\n              scheme: HTTPS\n              path: /readyz\n              port: http",
		"livenessProbe:\n            httpGet:\n              scheme: HTTPS\n              path: /healthz\n              port: http",
		"preStop:\n              httpGet:\n                scheme: HTTP\n                path: /drain\n                port: drain",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("TLS production fixture missing %q", want)
		}
	}

	service := serviceFromRender(t, rendered)
	for _, port := range service.Spec.Ports {
		if port.AppProtocol != nil && *port.AppProtocol == "kubernetes.io/h2c" {
			t.Fatalf("pod TLS Service port %q has h2c appProtocol", port.Name)
		}
	}

	enabled := append(append([]string{}, base...), "--set", "tls.enabled=true,tls.secretName=mecak8s-tls")
	customKeys := append(append([]string{}, enabled...), "--set", "tls.certKey=server.crt,tls.keyKey=server.key")
	rendered, err = helm(t, customKeys...)
	if err != nil {
		t.Fatalf("render TLS production values with custom keys: %v", err)
	}
	for _, want := range []string{
		"--tls-cert=/var/run/secrets/tls/server.crt",
		"--tls-key=/var/run/secrets/tls/server.key",
		"- name: tls\n          secret:\n            secretName: mecak8s-tls\n            defaultMode: 0440\n            items:\n              - {key: \"server.crt\", path: \"server.crt\"}\n              - {key: \"server.key\", path: \"server.key\"}",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("TLS custom-key render missing %q", want)
		}
	}
	for _, forbidden := range []string{`- {key: "tls.crt", path: "tls.crt"}`, `- {key: "tls.key", path: "tls.key"}`} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("TLS custom-key render unexpectedly retained %q", forbidden)
		}
	}

	for _, set := range []string{"tls.secretName=", "tls.certKey=", "tls.keyKey=", "tls.clientCA=ca.pem"} {
		args := append(append([]string{}, enabled...), "--set", set)
		if _, err := helm(t, args...); err == nil {
			t.Fatalf("render accepted invalid TLS configuration %q", set)
		}
	}
}

func TestMecak8sVMCPPOC_Scenario3_ChartTLSContract(t *testing.T) {
	args := kindVMCPArgs()
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render Kind TLS profile: %v", err)
	}
	for _, want := range []string{
		"--tls-cert=/var/run/secrets/tls/tls.crt",
		"--tls-key=/var/run/secrets/tls/tls.key",
		"name: tls",
		"mountPath: /var/run/secrets/tls",
		"readOnly: true",
		"secretName: mecak8s-tls",
		`- {key: "tls.crt", path: "tls.crt"}`,
		`- {key: "tls.key", path: "tls.key"}`,
		"name: oidc-ca",
		"mountPath: /var/run/secrets/oidc-ca",
		"secretName: fixture-ca",
		`- {key: "tls.crt", path: "tls.crt"}`,
		"--oidc-ca-cert-file=/var/run/secrets/oidc-ca/tls.crt",
		"--oidc-allow-private-https-issuer",
		"scheme: HTTPS",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("Kind TLS render missing %q", want)
		}
	}
	for _, missing := range []string{"tls.certKey=", "tls.keyKey=", "tls.secretName="} {
		if _, err := helm(t, append(append([]string{}, args...), "--set", missing)...); err == nil {
			t.Fatalf("render accepted incomplete TLS configuration %q", missing)
		}
	}
}

func TestMecak8sHelmChart_OIDC_RawDriverNetworkPolicyShape(t *testing.T) {
	args := append(productionArgs(), "--set", "oidc.enabled=true", "--set", "oidc.issuer=https://idp.example.com", "--set", "oidc.audience=mecatl")
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render oidc-enabled values: %v", err)
	}
	if !strings.Contains(rendered, "name: production-mecak8s-raw-driver") {
		t.Fatal("oidc-enabled render missing the raw-driver NetworkPolicy")
	}
	for _, want := range []string{
		"app.kubernetes.io/component: raw-driver",
		"app.kubernetes.io/component: agent",
		"port: 9090",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("raw-driver NetworkPolicy render missing %q", want)
		}
	}
}

func TestMecak8sHelmChart_ImagePullSecrets(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	if strings.Contains(rendered, "imagePullSecrets:") {
		t.Fatal("default render (imagePullSecrets unset) unexpectedly contains imagePullSecrets")
	}

	args := append(productionArgs(), "--set", "imagePullSecrets[0].name=ghcr-pull-secret")
	rendered, err = helm(t, args...)
	if err != nil {
		t.Fatalf("render with imagePullSecrets: %v", err)
	}
	if !strings.Contains(rendered, "imagePullSecrets:") || !strings.Contains(rendered, "- name: ghcr-pull-secret") {
		t.Fatal("render with imagePullSecrets set missing the projected pull secret")
	}
}

func TestMecak8sHelmChart_KindLiveProviderDisablesMock(t *testing.T) {
	args := append(kindVMCPArgs(),
		"--set", "mockProvider=false",
		"--set", "security.allowUnsafeRealProvider=true",
		"--set", "extraEnv[0].name=OPENROUTER_API_KEY",
		"--set", "extraEnv[0].valueFrom.secretKeyRef.name=mecak8s-live-provider",
		"--set", "extraEnv[0].valueFrom.secretKeyRef.key=OPENROUTER_API_KEY",
	)
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render Kind live-provider profile: %v", err)
	}
	container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
	if slices.Contains(container.Args, "--mock") {
		t.Fatal("Kind live-provider profile retained --mock")
	}
	env := workloadEnv(container)
	if len(env) != 1 || env[0].Name != "OPENROUTER_API_KEY" || env[0].ValueFrom == nil || env[0].ValueFrom.SecretKeyRef == nil || env[0].ValueFrom.SecretKeyRef.Name != "mecak8s-live-provider" {
		t.Fatalf("Kind live-provider environment = %#v", env)
	}
}

// TestMecak8sHelmChart_ProductMetricsInstallID pins the storage-free install-id
// contract: mecak8s keeps no local state, so a per-pod install-id
// file would mint a fresh, never-reused id on every restart. The chart instead
// provisions ONE id per release in a ConfigMap and mounts it as an env var, so
// both halves — the generated value and the reference to it — must render
// unconditionally, on the bare default values as well as a production fixture.
func TestMecak8sHelmChart_ProductMetricsInstallID(t *testing.T) {
	// A bare v4 UUID: nothing machine- or user-derived may appear here.
	uuidV4 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

	for _, tc := range []struct {
		name, release string
		args          []string
	}{
		{name: "production", release: "production", args: productionArgs()},
		{name: "kind", release: "kind", args: kindFixtureArgs()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helm(t, tc.args...)
			if err != nil {
				t.Fatalf("render: %v", err)
			}

			name := tc.release + "-mecak8s-install-id"
			cm := configMapFromRender(t, rendered, name)
			id := cm.Data["installId"]
			if !uuidV4.MatchString(id) {
				t.Fatalf("ConfigMap %q installId = %q, want a v4 UUID", name, id)
			}
			if cm.Labels["app.kubernetes.io/name"] != "mecak8s" {
				t.Fatalf("ConfigMap %q labels = %#v, want the chart's standard labels", name, cm.Labels)
			}

			container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
			var got *corev1.EnvVar
			for i := range container.Env {
				if container.Env[i].Name == installIDEnvVar {
					got = &container.Env[i]
				}
			}
			if got == nil {
				t.Fatalf("container environment = %#v, want %s", container.Env, installIDEnvVar)
			}
			// Referenced, never inlined: the id must come from the ConfigMap at
			// pod start, so a `helm upgrade` that reuses the existing ConfigMap
			// cannot be undone by a stale literal baked into the Deployment.
			ref := got.ValueFrom
			if got.Value != "" || ref == nil || ref.ConfigMapKeyRef == nil ||
				ref.ConfigMapKeyRef.Name != name || ref.ConfigMapKeyRef.Key != "installId" {
				t.Fatalf("%s = %#v, want a configMapKeyRef to %q/installId", installIDEnvVar, *got, name)
			}
		})
	}
}

func TestMecak8sHelmChart_ExtraEnv(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	if env := appEnv(deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Env); len(env) != 0 {
		t.Fatalf("default render (extraEnv unset) environment = %#v, want only the chart-owned ids", env)
	}
	for _, want := range []string{"name: " + installIDEnvVar, "name: " + installationIDEnvVar} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("default render missing chart-managed environment %q", want)
		}
	}

	args := append(productionArgs(),
		"--set", "extraEnv[0].name=OPENROUTER_API_KEY",
		"--set", "extraEnv[0].valueFrom.secretKeyRef.name=openrouter-key",
		"--set", "extraEnv[0].valueFrom.secretKeyRef.key=api-key",
	)
	rendered, err = helm(t, args...)
	if err != nil {
		t.Fatalf("render with extraEnv: %v", err)
	}
	for _, want := range []string{
		"name: OPENROUTER_API_KEY",
		"name: openrouter-key",
		"key: api-key",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("render with extraEnv set missing %q", want)
		}
	}
}

func TestMecak8sHelmChart_ConfigMountDefaultsAreEmpty(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render production values: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	if slices.Contains(container.Args, "--skills-conventional=true") || slices.Contains(container.Args, "--no-user-model") {
		t.Fatal("default render unexpectedly enables mounted configuration")
	}
	for _, env := range container.Env {
		if env.Name == "XDG_CONFIG_HOME" {
			t.Fatal("default render unexpectedly sets XDG_CONFIG_HOME")
		}
	}
	for _, mount := range container.VolumeMounts {
		if mount.Name == "mecatl-config" || mount.MountPath == "/etc/mecatl-config" {
			t.Fatal("default render unexpectedly mounts mecatl configuration")
		}
	}
	for _, volume := range deployment.Spec.Template.Spec.Volumes {
		if volume.Name == "mecatl-config" {
			t.Fatal("default render unexpectedly defines a mecatl configuration volume")
		}
	}
}

func TestMecak8sHelmChart_SkillsAutoDiscover(t *testing.T) {
	args := append(productionArgs(), "--set", "skills.autoDiscover=true")
	rendered, err := helm(t, args...)
	if err != nil {
		t.Fatalf("render with skill auto-discovery: %v", err)
	}
	container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
	if !slices.Contains(container.Args, "--skills-conventional=true") {
		t.Fatal("skills.autoDiscover did not render --skills-conventional=true")
	}
}

func TestMecak8sHelmChart_SchedulerEnabled(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  []string
		want bool
	}{
		{name: "default", want: false},
		{name: "disabled", set: []string{"--set", "scheduler.enabled=false"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helm(t, append(productionArgs(), tc.set...)...)
			if err != nil {
				t.Fatalf("render scheduler values: %v", err)
			}
			container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
			if got := slices.Contains(container.Args, "--no-scheduler"); got != tc.want {
				t.Fatalf("--no-scheduler rendered = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestMecak8sHelmChart_XDGConfigMapMount(t *testing.T) {
	rendered, err := helm(t, "template", "production", ".", "-f", "ci/config-mount-values.yaml")
	if err != nil {
		t.Fatalf("render XDG ConfigMap mount fixture: %v", err)
	}

	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	for _, want := range []string{"--skills-conventional=true", "--no-user-model"} {
		if !slices.Contains(container.Args, want) {
			t.Fatalf("agent args missing %q", want)
		}
	}
	if !slices.ContainsFunc(container.Env, func(env corev1.EnvVar) bool {
		return env.Name == "XDG_CONFIG_HOME" && env.Value == "/etc/mecatl-config"
	}) {
		t.Fatal("agent env missing XDG_CONFIG_HOME=/etc/mecatl-config")
	}
	if !slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
		return mount.Name == "mecatl-config" && mount.MountPath == "/etc/mecatl-config" && mount.ReadOnly
	}) {
		t.Fatal("agent volume mounts missing read-only mecatl configuration mount")
	}
	if !slices.ContainsFunc(deployment.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
		if volume.Name != "mecatl-config" || volume.ConfigMap == nil || volume.ConfigMap.Name != "mecatl-config-v1" {
			return false
		}
		return slices.ContainsFunc(volume.ConfigMap.Items, func(item corev1.KeyToPath) bool {
			return item.Key == "review-skill" && item.Path == "mecatl/skills/review/SKILL.md" && item.Mode != nil && *item.Mode == 0o444
		})
	}) {
		t.Fatal("pod volumes missing projected review skill")
	}
}

func TestMecak8sHelmChart_XDGImageVolumeSkillMount(t *testing.T) {
	rendered, err := helm(t, "template", "production", ".", "-f", "ci/config-mount-values.yaml")
	if err != nil {
		t.Fatalf("render XDG image volume fixture: %v", err)
	}

	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	if !slices.ContainsFunc(container.VolumeMounts, func(mount corev1.VolumeMount) bool {
		return mount.Name == "toolhive-review-skill" &&
			mount.MountPath == "/etc/mecatl-config/mecatl/skills/toolhive-review" && mount.ReadOnly
	}) {
		t.Fatal("agent volume mounts missing read-only ToolHive skill mount")
	}
	if !slices.ContainsFunc(deployment.Spec.Template.Spec.Volumes, func(volume corev1.Volume) bool {
		return volume.Name == "toolhive-review-skill" && volume.Image != nil &&
			volume.Image.Reference == "ghcr.io/example/toolhive-review-skill@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef" &&
			volume.Image.PullPolicy == corev1.PullIfNotPresent
	}) {
		t.Fatal("pod volumes missing digest-pinned ToolHive skill image")
	}
}

func TestMecak8sHelmChart_OpenAIProjectedServiceAccountToken(t *testing.T) {
	rendered, err := renderMCPValues(t, `
extraArgs:
  - --openai-base-url=https://llm-gateway.example.com/v1
  - --openai-bearer-token-file=/var/run/secrets/llm-gateway/token
extraVolumes:
  - name: llm-gateway-token
    projected:
      sources:
        - serviceAccountToken:
            path: token
            audience: api://mecak8s-llm-gateway
            expirationSeconds: 600
extraVolumeMounts:
  - name: llm-gateway-token
    mountPath: /var/run/secrets/llm-gateway
    readOnly: true
`)
	if err != nil {
		t.Fatalf("render projected OpenAI token: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	for _, arg := range []string{
		"--openai-base-url=https://llm-gateway.example.com/v1",
		"--openai-bearer-token-file=/var/run/secrets/llm-gateway/token",
	} {
		if !slices.Contains(container.Args, arg) {
			t.Fatalf("container args missing %q: %#v", arg, container.Args)
		}
	}
	if !slices.ContainsFunc(container.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == "llm-gateway-token" && m.MountPath == "/var/run/secrets/llm-gateway" && m.ReadOnly
	}) {
		t.Fatalf("container volume mounts missing read-only gateway token mount: %#v", container.VolumeMounts)
	}
	if !slices.ContainsFunc(deployment.Spec.Template.Spec.Volumes, func(v corev1.Volume) bool {
		if v.Name != "llm-gateway-token" || v.Projected == nil || len(v.Projected.Sources) != 1 {
			return false
		}
		token := v.Projected.Sources[0].ServiceAccountToken
		return token != nil && token.Path == "token" && token.Audience == "api://mecak8s-llm-gateway" && token.ExpirationSeconds != nil && *token.ExpirationSeconds == 600
	}) {
		t.Fatalf("pod volumes missing projected OpenAI ServiceAccount token: %#v", deployment.Spec.Template.Spec.Volumes)
	}
}

func TestMecak8sHelmChart_LoggingLevel(t *testing.T) {
	rendered, err := renderMCPValues(t, `
logging:
  level: debug
`)
	if err != nil {
		t.Fatalf("render logging level: %v", err)
	}
	args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
	if !slices.Contains(args, "--log-level=debug") {
		t.Fatalf("container args missing configured log level: %#v", args)
	}

	defaultRendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render default logging level: %v", err)
	}
	for _, arg := range deploymentFromRender(t, defaultRendered).Spec.Template.Spec.Containers[0].Args {
		if strings.HasPrefix(arg, "--log-level=") {
			t.Fatalf("default render unexpectedly set log level: %q", arg)
		}
	}
}

func TestMecak8sHelmChart_NewValuesAreSchemaValidated(t *testing.T) {
	for _, tc := range []struct {
		name string
		set  string
	}{
		{name: "unknown root key", set: "unknownConfigMountValue=true"},
		{name: "invalid logging level", set: "logging.level=trace"},
		{name: "extraArgs scalar", set: "extraArgs=--no-user-model"},
		{name: "skills auto-discover string", set: "skills.autoDiscover=not-a-bool"},
		{name: "unknown skills setting", set: "skills.unknown=true"},
		{name: "scheduler enabled string", set: "scheduler.enabled=not-a-bool"},
		{name: "unknown scheduler setting", set: "scheduler.unknown=true"},
		{name: "removed skillsConventional setting", set: "skillsConventional=true"},
		{name: "volume mount missing path", set: "extraVolumeMounts[0].name=mecatl-config"},
		{name: "volume name wrong type", set: "extraVolumes[0].name=true"},
		{name: "volume hostPath source", set: "extraVolumes[0].name=unsafe,extraVolumes[0].hostPath.path=/tmp"},
		{name: "volume unknown source", set: "extraVolumes[0].name=unknown,extraVolumes[0].unknown.name=value"},
		{name: "volume without source", set: "extraVolumes[0].name=missing-source"},
		{name: "volume with multiple sources", set: "extraVolumes[0].name=multiple,extraVolumes[0].configMap.name=config,extraVolumes[0].secret.secretName=secret"},
		{name: "image volume missing reference", set: "extraVolumes[0].name=skill,extraVolumes[0].image.pullPolicy=Always"},
		{name: "image volume empty reference", set: "extraVolumes[0].name=skill,extraVolumes[0].image.reference="},
		{name: "image volume invalid pull policy", set: "extraVolumes[0].name=skill,extraVolumes[0].image.reference=registry.example/skill@sha256:abc,extraVolumes[0].image.pullPolicy=Sometimes"},
		{name: "image volume unknown field", set: "extraVolumes[0].name=skill,extraVolumes[0].image.reference=registry.example/skill@sha256:abc,extraVolumes[0].image.unknown=true"},
		{name: "image volume with another source", set: "extraVolumes[0].name=multiple,extraVolumes[0].image.reference=registry.example/skill@sha256:abc,extraVolumes[0].configMap.name=config"},
		{name: "unsafe mount propagation", set: "extraVolumeMounts[0].name=config,extraVolumeMounts[0].mountPath=/config,extraVolumeMounts[0].mountPropagation=Bidirectional"},
		{name: "mount subpath and expression", set: "extraVolumeMounts[0].name=config,extraVolumeMounts[0].mountPath=/config,extraVolumeMounts[0].subPath=one,extraVolumeMounts[0].subPathExpr=$(VALUE)"},
		{name: "negative PDB max unavailable", set: "podDisruptionBudget.maxUnavailable=-1"},
		{name: "PDB percentage over 100", set: "podDisruptionBudget.maxUnavailable=101%"},
		{name: "invalid PDB max unavailable", set: "podDisruptionBudget.maxUnavailable=many"},
		{name: "unknown PDB setting", set: "podDisruptionBudget.unknown=true"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			args := append(productionArgs(), "--set", tc.set)
			if _, err := helm(t, args...); err == nil {
				t.Fatalf("render accepted malformed value %q", tc.set)
			}
		})
	}
}

func renderMCPValues(t *testing.T, values string) (string, error) {
	return renderMCPValuesWithArgs(t, productionArgs(), values)
}

func renderOAuthMCPValues(t *testing.T, values string) (string, error) {
	return renderMCPValuesWithArgs(t, brokerOAuthArgs(), values)
}

func renderMCPValuesWithArgs(t *testing.T, args []string, values string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp-values.yaml")
	if err := os.WriteFile(path, []byte(values), 0o600); err != nil {
		t.Fatalf("write MCP values: %v", err)
	}
	return helm(t, append(args, "-f", path)...)
}

func configMapFromRender(t *testing.T, rendered, name string) *corev1.ConfigMap {
	t.Helper()
	for _, document := range strings.Split(rendered, "\n---") {
		var cm corev1.ConfigMap
		if err := yaml.Unmarshal([]byte(document), &cm); err == nil && cm.Kind == "ConfigMap" && cm.Name == name {
			return &cm
		}
	}
	t.Fatalf("rendered chart has no ConfigMap %q", name)
	return nil
}

// TestMecak8sHelmChart_MCPDefaultsAreEmpty pins the zero-server opt-out:
// mecak8s defaults configured MCP profiles to broker authority, while the chart
// explicitly selects global mode when there is no MCP surface to serve.
func TestMecak8sHelmChart_MCPDefaultsAreEmpty(t *testing.T) {
	rendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render defaults: %v", err)
	}
	for _, forbidden := range []string{"--mcp-server", "MCP_", "MECATL_MCP_"} {
		if strings.Contains(rendered, forbidden) {
			t.Fatalf("default render unexpectedly contains MCP output %q", forbidden)
		}
	}
	for _, required := range []string{"--permission-config=/etc/mecatl-mcp/settings.yaml", "mcp-profile", "mode: global"} {
		if !strings.Contains(rendered, required) {
			t.Fatalf("default render missing global-mode opt-out %q", required)
		}
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	authority := runtimeMCPAuthorityFromConfigMap(t, profile)
	if authority.Mode() != mcpauthority.Global {
		t.Fatalf("zero-server runtime authority mode = %q, want global", authority.Mode())
	}
}

// TestMecak8sHelmChart_MCPPermissionConfigExtraArgPrecedesChartProfile pins
// first-file-wins config folding: the operator config must remain first.
func TestMecak8sHelmChart_MCPPermissionConfigExtraArgPrecedesChartProfile(t *testing.T) {
	rendered, err := renderMCPValues(t, `
extraArgs:
  - --permission-config=/etc/operator/settings.yaml
mcp:
  servers: []
`)
	if err != nil {
		t.Fatalf("render MCP permission-config override: %v", err)
	}
	args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
	operator := slices.Index(args, "--permission-config=/etc/operator/settings.yaml")
	chart := slices.Index(args, "--permission-config=/etc/mecatl-mcp/settings.yaml")
	if operator < 0 || chart < 0 || operator >= chart {
		t.Fatalf("permission-config args = %#v, want operator config before chart MCP profile", args)
	}
}

func TestMecak8sHelmChart_MCPStaticBearerNoneAndInsecureHTTP(t *testing.T) {
	rendered, err := renderMCPValues(t, `
mcp:
  servers:
    - name: public
      url: https://public.example/mcp
      auth: {mode: none}
    - name: internal_api
      url: http://mcp.mecatl.svc.cluster.local/mcp
      insecureHTTP: true
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: {name: internal-mcp, key: bearer-token}
`)
	if err != nil {
		t.Fatalf("render MCP static/no-auth values: %v", err)
	}
	container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
	for _, want := range []string{
		"--mcp-server=public=https://public.example/mcp",
		"--mcp-server=internal_api=http://mcp.mecatl.svc.cluster.local/mcp",
		"--mcp-server-insecure-http=internal_api",
	} {
		if !slices.Contains(container.Args, want) {
			t.Fatalf("MCP args missing %q: %#v", want, container.Args)
		}
	}
	env := workloadEnv(container)
	if len(env) != 1 || env[0].Name != "MCP_INTERNAL_API_TOKEN" ||
		env[0].Value != "" || env[0].ValueFrom == nil ||
		env[0].ValueFrom.SecretKeyRef == nil ||
		env[0].ValueFrom.SecretKeyRef.Name != "internal-mcp" ||
		env[0].ValueFrom.SecretKeyRef.Key != "bearer-token" {
		t.Fatalf("static bearer environment = %#v", env)
	}
	// The install-id and telemetry ConfigMaps are both unconditional, so the
	// OAuth-profile probe names the MCP settings ConfigMap specifically rather
	// than any ConfigMap.
	if strings.Contains(rendered, "production-mecak8s-mcp") || strings.Contains(rendered, "--permission-config=/etc/mecatl-mcp/settings.yaml") {
		t.Fatal("static/no-auth MCP render unexpectedly created an OAuth profile")
	}
}

func TestMecak8sHelmChart_MCPNoAuthRendersNoTokenEnv(t *testing.T) {
	rendered, err := renderMCPValues(t, `
mcp:
  servers:
    - name: public
      url: https://public.example/mcp
      auth: {mode: none}
`)
	if err != nil {
		t.Fatalf("render no-auth MCP values: %v", err)
	}
	container := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0]
	if env := workloadEnv(container); len(env) != 0 {
		t.Fatalf("no-auth MCP environment = %#v, want empty", env)
	}
}

func TestMecak8sHelmChart_MCPRuntimeOwnsLoopbackClassification(t *testing.T) {
	for _, rawURL := range []string{
		"http://127.0.0.1:9090/mcp",
		"http://LOCALHOST:9090/mcp",
		"http://[::1]:9090/mcp",
		"http://[0:0:0:0:0:0:0:1]:9090/mcp",
		"http://[0::1]:9090/mcp",
		"http://[::ffff:127.0.0.1]:9090/mcp",
		"http://[::ffff:7f00:1]:9090/mcp",
	} {
		t.Run(rawURL, func(t *testing.T) {
			if err := mcpadapter.ValidateClientURL(rawURL); err != nil {
				t.Fatalf("runtime does not recognize fixture as loopback: %v", err)
			}
			values := fmt.Sprintf(`
mcp:
  servers:
    - name: local
      url: %s
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: {name: local-mcp, key: token}
`, rawURL)
			rendered, err := renderMCPValues(t, values)
			if err != nil {
				t.Fatalf("chart rejected URL accepted by the runtime: %v", err)
			}
			args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
			if !slices.Contains(args, "--mcp-server=local="+rawURL) {
				t.Fatalf("loopback MCP server arg missing: %#v", args)
			}
			if slices.Contains(args, "--mcp-server-insecure-http=local") {
				t.Fatalf("loopback MCP server rendered an unrequested insecure acknowledgement: %#v", args)
			}
		})
	}
}

func TestMecak8sHelmChart_MCPLegacyURLSemanticsAreRuntimeValidated(t *testing.T) {
	cases := []struct {
		name        string
		url         string
		insecure    bool
		wantRuntime bool
	}{
		{name: "off-host HTTP bearer", url: "http://mcp.example/mcp"},
		{name: "stale HTTPS acknowledgement", url: "https://mcp.example/mcp", insecure: true},
		{name: "stale loopback acknowledgement", url: "http://[::ffff:7f00:1]/mcp", insecure: true},
		{name: "acknowledged off-host HTTP bearer", url: "http://mcp.example/mcp", insecure: true, wantRuntime: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ack := ""
			if tc.insecure {
				ack = "\n      insecureHTTP: true"
			}
			rendered, err := renderMCPValues(t, fmt.Sprintf(`
mcp:
  servers:
    - name: protected
      url: %s%s
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: {name: protected-mcp, key: token}
`, tc.url, ack))
			if err != nil {
				t.Fatalf("chart rejected structurally valid MCP values: %v", err)
			}

			fs := flag.NewFlagSet("mcp-runtime", flag.ContinueOnError)
			servers := cliconfig.RegisterMCPServerFlag(fs, "")
			var mcpArgs []string
			for _, arg := range deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args {
				if strings.HasPrefix(arg, "--mcp-server=") || strings.HasPrefix(arg, "--mcp-server-insecure-http=") {
					mcpArgs = append(mcpArgs, arg)
				}
			}
			if err := fs.Parse(mcpArgs); err != nil {
				t.Fatalf("parse rendered MCP args: %v", err)
			}
			t.Setenv("MCP_PROTECTED_TOKEN", "secret")
			err = servers.Finalize()
			if tc.wantRuntime && err != nil {
				t.Fatalf("runtime rejected rendered MCP args: %v", err)
			}
			if !tc.wantRuntime && err == nil {
				t.Fatal("runtime accepted semantically invalid rendered MCP args")
			}
		})
	}
}

func runtimeMCPAuthorityValidationError(t *testing.T, profile string) error {
	t.Helper()
	if err := permconfig.ValidateYAML([]byte(profile)); err != nil {
		return err
	}
	path := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
		t.Fatalf("write generated MCP profile: %v", err)
	}
	operator := permconfig.New(permconfig.Options{ExplicitFiles: []string{path}}).OperatorMCP()
	_, err := cliconfig.ResolveMCPAuthority(cliconfig.MCPAuthorityOptions{
		Operator: operator, DefaultMode: mcpauthority.Broker, BrokerSupported: true,
	})
	return err
}

func runtimeMCPAuthorityFromConfigMap(t *testing.T, profile string) *mcpauthority.Result {
	t.Helper()
	if err := permconfig.ValidateYAML([]byte(profile)); err != nil {
		t.Fatalf("generated MCP profile fails the runtime settings parser: %v\n%s", err, profile)
	}
	path := filepath.Join(t.TempDir(), "settings.yaml")
	if err := os.WriteFile(path, []byte(profile), 0o600); err != nil {
		t.Fatalf("write generated MCP profile: %v", err)
	}
	operator := permconfig.New(permconfig.Options{ExplicitFiles: []string{path}}).OperatorMCP()
	result, err := cliconfig.ResolveMCPAuthority(cliconfig.MCPAuthorityOptions{
		Operator: operator, DefaultMode: mcpauthority.Broker, BrokerSupported: true,
	})
	if err != nil {
		t.Fatalf("resolve generated MCP profile through runtime authority resolver: %v", err)
	}
	return result
}

func TestMecak8sHelmChart_MCPOAuthProfileUsesBrokerAuthority(t *testing.T) {
	rendered, err := renderOAuthMCPValues(t, `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: public
      url: https://public.example/mcp
      auth: {mode: none}
    - name: oauth_registered
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client:
            mode: preregistered
            preregistered:
              id: mecak8s
              secretKeyRef: {name: oauth-registered, key: client-secret}
          scopes: [mcp.read, mcp.write]
          requestRefreshToken: true
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`)
	if err != nil {
		t.Fatalf("render OAuth MCP values: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	container := deployment.Spec.Template.Spec.Containers[0]
	if !slices.Contains(container.Args, "--permission-config=/etc/mecatl-mcp/settings.yaml") {
		t.Fatal("OAuth render missing chart-managed --permission-config")
	}
	if slices.ContainsFunc(container.Args, func(arg string) bool { return strings.HasPrefix(arg, "--mcp-server=") }) {
		t.Fatal("broker routes must not be duplicated as legacy global flags")
	}
	env := workloadEnv(container)
	if len(env) != 1 || env[0].Name != "MECATL_MCP_OAUTH_REGISTERED_CLIENT_SECRET" || env[0].ValueFrom == nil || env[0].ValueFrom.SecretKeyRef == nil || env[0].ValueFrom.SecretKeyRef.Name != "oauth-registered" || env[0].ValueFrom.SecretKeyRef.Key != "client-secret" {
		t.Fatalf("OAuth environment is not SecretKeyRef-only: %#v", env)
	}
	cm := configMapFromRender(t, rendered, "production-mecak8s-mcp")
	profile := cm.Data["settings.yaml"]
	authority := runtimeMCPAuthorityFromConfigMap(t, profile)
	broker, ok := authority.Broker()
	if authority.Mode() != mcpauthority.Broker || !ok || broker.CallbackURL != "https://agent.example/mcp/authorization/callback" || len(broker.Routes) != 2 || broker.Routes[0].Name != "public" || broker.Routes[1].Name != "oauth_registered" {
		t.Fatalf("runtime broker authority = %#v, want callback and both broker routes", authority)
	}
	for _, forbidden := range []string{"client-secret", "credential-record", "credentials:", "profile:", "principal:"} {
		if strings.Contains(profile, forbidden) {
			t.Fatalf("broker profile leaks or enables forbidden field %q:\n%s", forbidden, profile)
		}
	}
	wantChecksum := fmt.Sprintf("%x", sha256.Sum256([]byte(profile)))
	if got := deployment.Spec.Template.Annotations["checksum/mcp-profile"]; got != wantChecksum {
		t.Fatalf("OAuth profile checksum = %q, want ConfigMap content checksum %q", got, wantChecksum)
	}
}

func TestMecak8sHelmChart_MCPOAuthDCRClientRendersExplicitOAuth2(t *testing.T) {
	rendered, err := renderOAuthMCPValues(t, `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: dcr_upstream
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          upstream:
            mode: oauth2
            oauth2:
              authorizationEndpoint: https://auth.example/authorize
              tokenEndpoint: https://auth.example/token
          client:
            mode: dcr
            dcr:
              discoveryURL: https://auth.example/.well-known/oauth-authorization-server
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`)
	if err != nil {
		t.Fatalf("render DCR MCP values: %v", err)
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	for _, want := range []string{"mode: dcr", "discovery_url: \"https://auth.example/.well-known/oauth-authorization-server\"", "mode: oauth2"} {
		if !strings.Contains(profile, want) {
			t.Fatalf("DCR profile missing %q:\n%s", want, profile)
		}
	}
	if strings.Contains(rendered, "MECATL_MCP_DCR_UPSTREAM_CLIENT_SECRET") {
		t.Fatalf("DCR must not render a client secret environment variable:\n%s", rendered)
	}
	_ = runtimeMCPAuthorityFromConfigMap(t, profile)
}

func TestMecak8sHelmChart_MCPOAuthDCRClientRejectsInvalidValues(t *testing.T) {
	const valid = `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: dcr_upstream
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          upstream:
            mode: oauth2
            oauth2:
              authorizationEndpoint: https://auth.example/authorize
              tokenEndpoint: https://auth.example/token
          client:
            mode: dcr
            dcr:
              discoveryURL: https://auth.example/.well-known/oauth-authorization-server
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	for name, values := range map[string]string{
		"missing discovery URL":              strings.Replace(valid, "              discoveryURL: https://auth.example/.well-known/oauth-authorization-server\n", "", 1),
		"non HTTPS discovery URL":            strings.Replace(valid, "https://auth.example/.well-known/oauth-authorization-server", "http://auth.example/.well-known/oauth-authorization-server", 1),
		"mixed preregistered client payload": strings.Replace(valid, "            dcr:\n", "            preregistered: {id: client, secretKeyRef: {name: client, key: secret}}\n            dcr:\n", 1),
		"mixed CIMD client payload":          strings.Replace(valid, "            dcr:\n", "            cimd: {documentURL: https://client.example/mecatl.json}\n            dcr:\n", 1),
		"OIDC upstream":                      strings.Replace(valid, "            mode: oauth2\n            oauth2:\n              authorizationEndpoint: https://auth.example/authorize\n              tokenEndpoint: https://auth.example/token", "            mode: oidc", 1),
	} {
		t.Run(name, func(t *testing.T) {
			if output, err := renderOAuthMCPValues(t, values); err == nil {
				t.Fatalf("malformed DCR values rendered successfully:\n%s", output)
			}
		})
	}
}

func TestMecak8sHelmChart_MCPOAuthUpstreamOAuth2OmitsIssuerAndRendersEndpoints(t *testing.T) {
	rendered, err := renderOAuthMCPValues(t, `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: github
      url: https://api.githubcopilot.com/mcp/
      auth:
        mode: oauth
        oauth:
          upstream:
            mode: oauth2
            oauth2:
              authorizationEndpoint: https://github.com/login/oauth/authorize
              tokenEndpoint: https://github.com/login/oauth/access_token
          client:
            mode: preregistered
            preregistered:
              id: github-app
              secretKeyRef: {name: github-oauth, key: client-secret}
          scopes: [repo, read:org, read:user]
          requestRefreshToken: true
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`)
	if err != nil {
		t.Fatalf("render oauth2-upstream MCP values: %v", err)
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	if strings.Contains(profile, "issuer:") {
		t.Fatalf("oauth2-upstream render must omit issuer:\n%s", profile)
	}
	for _, want := range []string{
		"mode: oauth2",
		"authorization_endpoint: \"https://github.com/login/oauth/authorize\"",
		"token_endpoint: \"https://github.com/login/oauth/access_token\"",
	} {
		if !strings.Contains(profile, want) {
			t.Fatalf("oauth2-upstream render missing %q:\n%s", want, profile)
		}
	}
	authority := runtimeMCPAuthorityFromConfigMap(t, profile)
	broker, ok := authority.Broker()
	if authority.Mode() != mcpauthority.Broker || !ok || len(broker.Routes) != 1 || broker.Routes[0].Name != "github" {
		t.Fatalf("runtime broker authority = %#v, want a single github route", authority)
	}
}

func TestMecak8sHelmChart_MCPOAuthDefaultUpstreamStillRendersIssuer(t *testing.T) {
	rendered, err := renderOAuthMCPValues(t, `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: corporate
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client:
            mode: preregistered
            preregistered:
              id: mecak8s
              secretKeyRef: {name: corporate-oauth, key: client-secret}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`)
	if err != nil {
		t.Fatalf("render default-upstream MCP values: %v", err)
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	if !strings.Contains(profile, "issuer: \"https://issuer.example\"") {
		t.Fatalf("default (no upstream) render must keep issuer:\n%s", profile)
	}
	if strings.Contains(profile, "upstream:") {
		t.Fatalf("default (no upstream) render must not emit an upstream block:\n%s", profile)
	}
	_ = runtimeMCPAuthorityFromConfigMap(t, profile)
}

const mcpOAuthTrustValues = `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: Calendar
      url: https://calendar.internal/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://auth.internal
          client:
            mode: preregistered
            preregistered:
              id: mecak8s
              secretKeyRef: {name: calendar-oauth, key: client-secret}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
          trust:
            caSecret: {secretName: calendar-ca, key: ca.crt}
            allowPrivateAddresses: true
    - name: public_oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client:
            mode: cimd
            cimd: {documentURL: https://issuer.example/client.json}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`

// TestMecak8sHelmChart_MCPOAuthTrustMountsCAAndRendersSettings renders a
// server's trust.caSecret as a read-only projected file at the ca_file path
// settings.yaml names, and leaves a server without trust untouched.
func TestMecak8sHelmChart_MCPOAuthTrustMountsCAAndRendersSettings(t *testing.T) {
	rendered, err := renderOAuthMCPValues(t, mcpOAuthTrustValues)
	if err != nil {
		t.Fatalf("render MCP trust values: %v\n%s", err, rendered)
	}
	const caDir = "/var/run/secrets/mcp-server-ca"
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	broker, ok := runtimeMCPAuthorityFromConfigMap(t, profile).Broker()
	if !ok || len(broker.Routes) != 2 {
		t.Fatalf("runtime broker routes = %#v\n%s", broker.Routes, profile)
	}
	if got := broker.Routes[0].Auth.OAuth.Trust; got == nil || got.CAFile != caDir+"/calendar/ca.crt" || !got.AllowPrivateAddresses {
		t.Fatalf("Calendar trust = %#v\n%s", got, profile)
	}
	if got := broker.Routes[1].Auth.OAuth.Trust; got != nil {
		t.Fatalf("server without trust rendered %#v\n%s", got, profile)
	}
	spec := deploymentFromRender(t, rendered).Spec.Template.Spec
	m := slices.IndexFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "mcp-server-ca" })
	if m < 0 || !spec.Containers[0].VolumeMounts[m].ReadOnly || spec.Containers[0].VolumeMounts[m].MountPath != caDir {
		t.Fatalf("the MCP server CA is not mounted read-only at %s: %+v", caDir, spec.Containers[0].VolumeMounts)
	}
	i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "mcp-server-ca" })
	if i < 0 || spec.Volumes[i].Projected == nil || spec.Volumes[i].Projected.DefaultMode == nil || *spec.Volumes[i].Projected.DefaultMode != 0o440 {
		t.Fatalf("mcp-server-ca is not a 0440 projected volume: %+v", spec.Volumes)
	}
	projected := map[string]string{}
	for _, source := range spec.Volumes[i].Projected.Sources {
		for _, item := range source.Secret.Items {
			projected[item.Path] = source.Secret.Name + "/" + item.Key
		}
	}
	if want := map[string]string{"calendar/ca.crt": "calendar-ca/ca.crt"}; !reflect.DeepEqual(projected, want) {
		t.Fatalf("projected MCP server CAs = %v, want %v", projected, want)
	}

	withoutTrust, err := renderOAuthMCPValues(t, strings.Replace(mcpOAuthTrustValues, "          trust:\n            caSecret: {secretName: calendar-ca, key: ca.crt}\n            allowPrivateAddresses: true\n", "", 1))
	if err != nil {
		t.Fatalf("render MCP values without trust: %v\n%s", err, withoutTrust)
	}
	if strings.Contains(withoutTrust, "mcp-server-ca") || strings.Contains(withoutTrust, "trust:") {
		t.Fatalf("render without trust mounts or names a CA:\n%s", withoutTrust)
	}

	// A provider at a private address may have a publicly trusted certificate,
	// so allowPrivateAddresses renders without a CA, and mounts none.
	privateOnly, err := renderOAuthMCPValues(t, strings.Replace(mcpOAuthTrustValues, "            caSecret: {secretName: calendar-ca, key: ca.crt}\n", "", 1))
	if err != nil {
		t.Fatalf("render MCP values with private addresses and no CA: %v\n%s", err, privateOnly)
	}
	profile = configMapFromRender(t, privateOnly, "production-mecak8s-mcp").Data["settings.yaml"]
	broker, ok = runtimeMCPAuthorityFromConfigMap(t, profile).Broker()
	if !ok || len(broker.Routes) != 2 {
		t.Fatalf("runtime broker routes = %#v\n%s", broker.Routes, profile)
	}
	if got := broker.Routes[0].Auth.OAuth.Trust; got == nil || got.CAFile != "" || !got.AllowPrivateAddresses {
		t.Fatalf("Calendar trust without a CA = %#v\n%s", got, profile)
	}
	if strings.Contains(privateOnly, "mcp-server-ca") {
		t.Fatalf("render without a CA mounts one:\n%s", privateOnly)
	}

	// A trust with neither a CA nor private addresses renders nothing.
	neither, err := renderOAuthMCPValues(t, strings.Replace(mcpOAuthTrustValues, "            caSecret: {secretName: calendar-ca, key: ca.crt}\n            allowPrivateAddresses: true\n", "            allowPrivateAddresses: false\n", 1))
	if err != nil {
		t.Fatalf("render MCP values with an empty trust: %v\n%s", err, neither)
	}
	if strings.Contains(neither, "mcp-server-ca") || strings.Contains(neither, "trust:") {
		t.Fatalf("render with an empty trust mounts or names a CA:\n%s", neither)
	}
}

func TestMecak8sHelmChart_MCPOAuthTrustRejectsInvalidValues(t *testing.T) {
	const trust = "          trust:\n            caSecret: {secretName: calendar-ca, key: ca.crt}\n            allowPrivateAddresses: true\n"
	for name, tc := range map[string]struct{ trust, want string }{
		"CA Secret without key": {"          trust:\n            caSecret: {secretName: calendar-ca, key: \"\"}\n", "mcp.servers[Calendar].auth.oauth.trust.caSecret.key is required"},
		"CA key without Secret": {"          trust:\n            caSecret: {secretName: \"\", key: ca.crt}\n", "mcp.servers[Calendar].auth.oauth.trust.caSecret.secretName is required"},
		"unknown trust key":     {"          trust:\n            caFile: /etc/ca.crt\n", "caFile"},
	} {
		t.Run(name, func(t *testing.T) {
			output, err := renderOAuthMCPValues(t, strings.Replace(mcpOAuthTrustValues, trust, tc.trust, 1))
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("render = %v, want failure %q:\n%s", err, tc.want, output)
			}
		})
	}
}

func TestMecak8sHelmChart_MCPOAuthUpstreamModeIsSchemaValidated(t *testing.T) {
	base := `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: github
      url: https://api.githubcopilot.com/mcp/
      auth:
        mode: oauth
        oauth:
          client:
            mode: preregistered
            preregistered:
              id: github-app
              secretKeyRef: {name: github-oauth, key: client-secret}
          scopes: [repo]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	if _, err := renderOAuthMCPValues(t, base); err == nil {
		t.Fatal("schema accepted oauth server with neither issuer nor upstream")
	}
	oidcWithOAuth2 := base + `          issuer: https://issuer.example
          upstream: {mode: oidc, oauth2: {authorizationEndpoint: https://issuer.example/authorize, tokenEndpoint: https://issuer.example/token}}
`
	if _, err := renderOAuthMCPValues(t, oidcWithOAuth2); err == nil {
		t.Fatal("schema accepted upstream.mode: oidc carrying an oauth2 payload")
	}
	oauth2WithIssuer := base + `          issuer: https://issuer.example
          upstream: {mode: oauth2, oauth2: {authorizationEndpoint: https://github.com/login/oauth/authorize, tokenEndpoint: https://github.com/login/oauth/access_token}}
`
	if _, err := renderOAuthMCPValues(t, oauth2WithIssuer); err == nil {
		t.Fatal("schema accepted upstream.mode: oauth2 alongside issuer")
	}
}

func TestMecak8sHelmChart_MCPOAuthToolsRenderStaticCatalogue(t *testing.T) {
	rendered, err := renderOAuthMCPValues(t, `
mcp:
  broker:
    callbackURL: https://agent.example/mcp/authorization/callback
  servers:
    - name: github
      url: https://api.githubcopilot.com/mcp/
      auth:
        mode: oauth
        oauth:
          upstream:
            mode: oauth2
            oauth2:
              authorizationEndpoint: https://github.com/login/oauth/authorize
              tokenEndpoint: https://github.com/login/oauth/access_token
          client:
            mode: preregistered
            preregistered:
              id: github-app
              secretKeyRef: {name: github-oauth, key: client-secret}
          scopes: [repo]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
          tools:
            - name: get_me
              description: Get the authenticated user
              inputSchema: {type: object, properties: {}}
              readOnly: true
`)
	if err != nil {
		t.Fatalf("render MCP values with static tools: %v", err)
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	for _, want := range []string{"tools:", "name: \"get_me\"", "description: \"Get the authenticated user\"", "read_only: true"} {
		if !strings.Contains(profile, want) {
			t.Fatalf("static-tools render missing %q:\n%s", want, profile)
		}
	}
	authority := runtimeMCPAuthorityFromConfigMap(t, profile)
	broker, ok := authority.Broker()
	if authority.Mode() != mcpauthority.Broker || !ok || len(broker.Routes) != 1 {
		t.Fatalf("runtime broker authority = %#v, want the single static-tools route", authority)
	}
}

func TestMecak8sHelmChart_MCPOAuthBrokerCallbackValidation(t *testing.T) {
	missing := `
mcp:
  broker: {callbackURL: ""}
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client: {mode: cimd, cimd: {documentURL: https://issuer.example/client.json}}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	if _, err := renderMCPValues(t, missing); err == nil {
		t.Fatal("render accepted OAuth MCP values without mcp.broker.callbackURL")
	}
	invalid := strings.Replace(missing, "callbackURL: \"\"", "callbackURL: https://agent.example/%zz", 1)
	rendered, err := renderOAuthMCPValues(t, invalid)
	if err != nil {
		t.Fatalf("chart rejected structurally valid callback before runtime validation: %v", err)
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	if err := runtimeMCPAuthorityValidationError(t, profile); err == nil {
		t.Fatalf("runtime authority resolver accepted invalid callback URL:\n%s", profile)
	}
}

func TestMecak8sHelmChart_MCPOAuthBrokerDeploymentPrerequisites(t *testing.T) {
	oauth := `
mcp:
  broker: {callbackURL: https://agent.example/callback}
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client: {mode: cimd, cimd: {documentURL: https://issuer.example/client.json}}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	if _, err := renderMCPValues(t, oauth+"oidc: {enabled: false}\n"); err == nil {
		t.Fatal("render accepted OAuth broker without OIDC caller identity")
	}
	noOAuth := `mcp:
  broker: {callbackURL: https://agent.example/callback}
  servers:
    - name: public
      url: https://public.example/mcp
      auth: {mode: none}
`
	if _, err := renderMCPValues(t, noOAuth); err == nil {
		t.Fatal("render accepted callback without an OAuth route")
	}

	twoOAuth := oauth + `    - name: second
      url: https://second.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://second-issuer.example
          client: {mode: cimd, cimd: {documentURL: https://second-issuer.example/client.json}}
          scopes: [calendar.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	rendered, err := renderOAuthMCPValues(t, twoOAuth)
	if err != nil {
		t.Fatalf("render two OAuth broker routes: %v", err)
	}
	profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
	authority := runtimeMCPAuthorityFromConfigMap(t, profile)
	broker, ok := authority.Broker()
	if !ok || len(broker.Routes) != 2 || broker.Routes[0].Name != "oauth" || broker.Routes[1].Name != "second" {
		t.Fatalf("runtime broker routes = %#v, selected %t", broker.Routes, ok)
	}
}

// TestMecak8sHelmChart_MCPBrokerRequiresSingleReplica pins I-4: broker session,
// grant, and authorization-transaction state is process-local, so the chart
// must refuse any replicaCount other than 1 whenever mcp.broker.callbackURL is
// set — including the chart's own default of 2, which is the actual scenario
// a caller hits by simply enabling broker mode without also thinking to touch
// replicaCount.
func TestMecak8sHelmChart_MCPBrokerRequiresSingleReplica(t *testing.T) {
	oauth := `
mcp:
  broker: {callbackURL: https://agent.example/callback}
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client: {mode: cimd, cimd: {documentURL: https://issuer.example/client.json}}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	for _, tc := range []struct {
		name    string
		args    []string
		wantErr bool
	}{
		{name: "default replicaCount rejected", args: secureProductionArgs(), wantErr: true},
		{name: "two replicas rejected", args: append(secureProductionArgs(), "--set", "replicaCount=2"), wantErr: true},
		{name: "three replicas rejected", args: append(secureProductionArgs(), "--set", "replicaCount=3"), wantErr: true},
		{name: "single replica accepted", args: append(secureProductionArgs(), "--set", "replicaCount=1"), wantErr: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := renderMCPValuesWithArgs(t, tc.args, oauth)
			if tc.wantErr {
				if err == nil {
					t.Fatal("render accepted a non-1 replicaCount in broker mode")
				}
				return
			}
			if err != nil {
				t.Fatalf("render rejected replicaCount=1 in broker mode: %v", err)
			}
			deployment := deploymentFromRender(t, rendered)
			if deployment.Spec.Replicas == nil || *deployment.Spec.Replicas != 1 {
				t.Fatalf("Spec.Replicas = %v, want 1", deployment.Spec.Replicas)
			}
			if pdb := pdbFromRender(t, rendered); pdb != nil {
				t.Fatalf("a PDB was rendered at replicaCount=1: %#v", pdb)
			}
		})
	}
}

// TestMecak8sHelmChart_MCPBrokerUsesRecreateStrategy pins I-5: a surge rollout
// (the RollingUpdate default) briefly runs a second broker incarnation
// alongside the old one, which can receive traffic bound to the old pod's
// process-local session/grant state. Broker mode must render Recreate; every
// other configuration keeps the default RollingUpdate.
func TestMecak8sHelmChart_MCPBrokerUsesRecreateStrategy(t *testing.T) {
	oauth := `
mcp:
  broker: {callbackURL: https://agent.example/callback}
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client: {mode: cimd, cimd: {documentURL: https://issuer.example/client.json}}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	rendered, err := renderOAuthMCPValues(t, oauth)
	if err != nil {
		t.Fatalf("render broker OAuth values: %v", err)
	}
	deployment := deploymentFromRender(t, rendered)
	if deployment.Spec.Strategy.Type != appsv1.RecreateDeploymentStrategyType || deployment.Spec.Strategy.RollingUpdate != nil {
		t.Fatalf("broker mode strategy = %#v, want Recreate with no RollingUpdate", deployment.Spec.Strategy)
	}

	defaultRendered, err := helm(t, productionArgs()...)
	if err != nil {
		t.Fatalf("render default values: %v", err)
	}
	defaultDeployment := deploymentFromRender(t, defaultRendered)
	if defaultDeployment.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType ||
		defaultDeployment.Spec.Strategy.RollingUpdate == nil ||
		defaultDeployment.Spec.Strategy.RollingUpdate.MaxSurge.IntValue() != 1 ||
		defaultDeployment.Spec.Strategy.RollingUpdate.MaxUnavailable.IntValue() != 0 {
		t.Fatalf("default strategy = %#v, want RollingUpdate{maxSurge:1,maxUnavailable:0}", defaultDeployment.Spec.Strategy)
	}

	nonOAuth := `mcp:
  servers:
    - name: public
      url: https://public.example/mcp
      auth: {mode: none}
`
	nonOAuthRendered, err := renderMCPValues(t, nonOAuth)
	if err != nil {
		t.Fatalf("render non-OAuth MCP values: %v", err)
	}
	nonOAuthDeployment := deploymentFromRender(t, nonOAuthRendered)
	if nonOAuthDeployment.Spec.Strategy.Type != appsv1.RollingUpdateDeploymentStrategyType {
		t.Fatalf("non-OAuth MCP strategy = %#v, want RollingUpdate", nonOAuthDeployment.Spec.Strategy)
	}
}

// TestMecak8sHelmChart_MCPMixedAuthRejectedInEitherOrder pins P2-12: the
// staticBearer/OAuth conflict check must count both modes over the complete
// server list before validating, not increment and check in the same pass —
// which made the rejection depend on list order.
func TestMecak8sHelmChart_MCPMixedAuthRejectedInEitherOrder(t *testing.T) {
	const wantMessage = "mcp.servers staticBearer is unsupported with broker OAuth"
	for _, tc := range []struct {
		name   string
		values string
	}{
		{
			name: "oauth first",
			values: `mcp:
  broker: {callbackURL: https://agent.example/callback}
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client: {mode: cimd, cimd: {documentURL: https://issuer.example/client.json}}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
    - name: legacy
      url: https://legacy.example/mcp
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: {name: legacy-mcp, key: bearer-token}
`,
		},
		{
			name: "staticBearer first",
			values: `mcp:
  broker: {callbackURL: https://agent.example/callback}
  servers:
    - name: legacy
      url: https://legacy.example/mcp
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: {name: legacy-mcp, key: bearer-token}
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client: {mode: cimd, cimd: {documentURL: https://issuer.example/client.json}}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := renderOAuthMCPValues(t, tc.values)
			if err == nil {
				t.Fatal("render accepted a mixed staticBearer/oauth server list")
			}
			if !strings.Contains(rendered, wantMessage) {
				t.Fatalf("render output = %q, want it to contain %q", rendered, wantMessage)
			}
		})
	}
}

func TestMecak8sHelmChart_MCPStructuralValidation(t *testing.T) {
	validStatic := `
mcp:
  servers:
    - name: github
      url: https://mcp.example/mcp
      auth:
        mode: staticBearer
        staticBearer:
          secretKeyRef: {name: mcp-secret, key: token}
`
	validOAuth := `
mcp:
  broker:
    callbackURL: https://agent.example/callback
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client:
            mode: cimd
            cimd: {documentURL: https://client.example/mecatl.json}
          scopes: [mcp.read]
          network:
            additionalOrigins: [https://client.example]
            privateOrigins: []
            maxRedirects: 0
`
	if _, err := renderOAuthMCPValues(t, strings.Replace(validOAuth, "https://mcp.example/mcp", "https://mcp.example/MCP%2Fv1", 1)); err != nil {
		t.Fatalf("render rejected a canonical escaped OAuth resource URL: %v", err)
	}

	cases := map[string]string{
		"bad name":           strings.Replace(validStatic, "name: github", "name: bad-name", 1),
		"double underscore":  strings.Replace(validStatic, "name: github", "name: bad__name", 1),
		"missing secret ref": strings.Replace(validStatic, "secretKeyRef: {name: mcp-secret, key: token}", "secretKeyRef: {name: mcp-secret}", 1),
		"inline token":       strings.Replace(validStatic, "secretKeyRef: {name: mcp-secret, key: token}", "token: literal-secret", 1),
		"malformed union":    strings.Replace(validStatic, "staticBearer:\n", "oauth: {}\n        staticBearer:\n", 1),
		"duplicate case insensitive": validStatic + `    - name: GitHub
      url: https://other.example/mcp
      auth: {mode: none}
`,
		"generated env collision": validStatic + `extraEnv:
  - name: MCP_GITHUB_TOKEN
    value: forbidden
`,
		"oauth insecure": `
mcp:
  servers:
    - name: oauth
      url: http://mcp.example/mcp
      insecureHTTP: true
      auth:
        mode: oauth
        oauth: {}
`,
		"missing broker callback": strings.Replace(validOAuth, "    callbackURL: https://agent.example/callback\n", "", 1),
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := renderMCPValues(t, values); err == nil {
				t.Fatal("render accepted invalid MCP values")
			}
		})
	}
}

func TestMecak8sHelmChart_MCPOAuthURLSemanticsAreRuntimeValidated(t *testing.T) {
	valid := `
mcp:
  broker:
    callbackURL: https://agent.example/callback
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client:
            mode: cimd
            cimd: {documentURL: https://client.example/mecatl.json}
          scopes: [mcp.read]
          network:
            additionalOrigins: [https://client.example]
            privateOrigins: []
            maxRedirects: 0
`
	cases := map[string]string{
		"HTTP resource":                strings.Replace(valid, "https://mcp.example/mcp", "http://mcp.example/mcp", 1),
		"malformed resource escape":    strings.Replace(valid, "https://mcp.example/mcp", "https://mcp.example/%zz", 1),
		"resource underscore hostname": strings.Replace(valid, "https://mcp.example/mcp", "https://mcp_bad.example/mcp", 1),
		"issuer zero port":             strings.Replace(valid, "https://issuer.example", "https://issuer.example:0", 1),
		"issuer port out of range":     strings.Replace(valid, "https://issuer.example", "https://issuer.example:65536", 1),
		"expanded IPv6 issuer":         strings.Replace(valid, "https://issuer.example", "https://[0:0:0:0:0:0:0:1]", 1),
		"padded IPv6 issuer":           strings.Replace(valid, "https://issuer.example", "https://[2001:0db8::1]", 1),
		"CIMD origin not allowed":      strings.Replace(valid, "additionalOrigins: [https://client.example]", "additionalOrigins: []", 1),
		"private origin not allowed":   strings.Replace(valid, "privateOrigins: []", "privateOrigins: [https://private.example]", 1),
	}
	for name, values := range cases {
		t.Run(name, func(t *testing.T) {
			rendered, err := renderOAuthMCPValues(t, values)
			if err != nil {
				t.Fatalf("chart rejected structurally valid OAuth values before runtime validation: %v", err)
			}
			profile := configMapFromRender(t, rendered, "production-mecak8s-mcp").Data["settings.yaml"]
			if err := runtimeMCPAuthorityValidationError(t, profile); err == nil {
				t.Fatalf("runtime settings parser accepted semantically invalid OAuth profile:\n%s", profile)
			}
		})
	}
}

func TestMecak8sHelmChart_MCPOAuthProfileChecksumDrivesRollout(t *testing.T) {
	values := `
mcp:
  broker:
    callbackURL: https://agent.example/callback
  servers:
    - name: oauth
      url: https://mcp.example/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://issuer.example
          client:
            mode: cimd
            cimd: {documentURL: https://issuer.example/client.json}
          scopes: [mcp.read]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
`
	first, err := renderOAuthMCPValues(t, values)
	if err != nil {
		t.Fatalf("render first OAuth profile: %v", err)
	}
	second, err := renderOAuthMCPValues(t, strings.Replace(values, "scopes: [mcp.read]", "scopes: [mcp.read, mcp.write]", 1))
	if err != nil {
		t.Fatalf("render changed OAuth profile: %v", err)
	}
	firstSum := deploymentFromRender(t, first).Spec.Template.Annotations["checksum/mcp-profile"]
	secondSum := deploymentFromRender(t, second).Spec.Template.Annotations["checksum/mcp-profile"]
	if firstSum == "" || secondSum == "" || firstSum == secondSum {
		t.Fatalf("OAuth profile checksums = %q and %q; profile change must roll pods", firstSum, secondSum)
	}
}

// TestShippedAllowAllDefaultsDeclareCheckerChoice pins the chart's checker
// choice: with no guardrails.model or guardrails.disabled the chart passes no
// guardrails flag, so mecak8s inherits the checker from mounted settings (auto
// renders that only with guardrails.fromSettings); a model renders
// --guardrails-model; disabled renders the --guardrails=off kill-switch.
// permissionMode renders --permission-mode.
func TestShippedAllowAllDefaultsDeclareCheckerChoice(t *testing.T) {
	cases := []struct {
		name     string
		extra    []string
		mode     string
		guardArg string // the single expected --guardrails* arg; empty means none
	}{
		{name: "fromSettings inherits the settings checker", mode: "auto"},
		{name: "model declares checker", extra: []string{"--set", "guardrails.fromSettings=false", "--set-string", "guardrails.model=openrouter/checker"}, mode: "auto", guardArg: "--guardrails-model=openrouter/checker"},
		{name: "disabled declares the kill-switch", extra: []string{"--set", "guardrails.fromSettings=false,permissionMode=yolo,guardrails.disabled=true"}, mode: "yolo", guardArg: "--guardrails=off"},
		{name: "yolo inherits", extra: []string{"--set", "guardrails.fromSettings=false,permissionMode=yolo"}, mode: "yolo"},
		{name: "default mode", extra: []string{"--set", "guardrails.fromSettings=false,permissionMode=default"}, mode: "default"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helm(t, append(secureProductionArgs(), tc.extra...)...)
			if err != nil {
				t.Fatalf("render: %v\n%s", err, rendered)
			}
			args := deploymentFromRender(t, rendered).Spec.Template.Spec.Containers[0].Args
			if !slices.Contains(args, "--permission-mode="+tc.mode) {
				t.Fatalf("args lack --permission-mode=%s: %q", tc.mode, args)
			}
			var guard []string
			for _, a := range args {
				if strings.HasPrefix(a, "--posture") || a == "--yolo" {
					t.Fatalf("args still use deprecated alias %q: %q", a, args)
				}
				if strings.HasPrefix(a, "--guardrails") {
					guard = append(guard, a)
				}
			}
			var want []string
			if tc.guardArg != "" {
				want = []string{tc.guardArg}
			}
			if !slices.Equal(guard, want) {
				t.Fatalf("guardrails args = %q, want %q", guard, want)
			}
		})
	}
}

// TestPermissionModeValuesAreValidated pins the chart-owned permission mode and
// checker: an unknown permissionMode, a mode or guardrails flag in extraArgs,
// more than one checker choice, or auto without a checker fail rendering with a
// message naming the fix.
func TestPermissionModeValuesAreValidated(t *testing.T) {
	cases := []struct {
		name  string
		extra []string
		want  []string
	}{
		// The schema enum rejects it first; its message format varies by Helm version.
		{name: "unknown mode", extra: []string{"--set", "permissionMode=trusted"}, want: []string{"permissionMode", "accept-edits"}},
		{name: "posture in extraArgs", extra: []string{"--set", "extraArgs[0]=--posture=strict"}, want: []string{"--posture=strict", "permissionMode"}},
		{name: "split posture in extraArgs", extra: []string{"--set", "extraArgs[0]=--posture,extraArgs[1]=auto"}, want: []string{"--posture", "permissionMode"}},
		{name: "permission-mode in extraArgs", extra: []string{"--set", "extraArgs[0]=--permission-mode=yolo"}, want: []string{"--permission-mode=yolo", "permissionMode"}},
		{name: "yolo in extraArgs", extra: []string{"--set", "extraArgs[0]=--yolo"}, want: []string{"--yolo", "permissionMode"}},
		// Go's flag parser also accepts single-dash long flags.
		{name: "single-dash posture in extraArgs", extra: []string{"--set", "extraArgs[0]=-posture=strict"}, want: []string{"-posture=strict", "permissionMode"}},
		{name: "single-dash split posture in extraArgs", extra: []string{"--set", "extraArgs[0]=-posture,extraArgs[1]=strict"}, want: []string{"-posture", "permissionMode"}},
		{name: "single-dash permission-mode in extraArgs", extra: []string{"--set", "extraArgs[0]=-permission-mode=yolo"}, want: []string{"-permission-mode=yolo", "permissionMode"}},
		{name: "single-dash split permission-mode in extraArgs", extra: []string{"--set", "extraArgs[0]=-permission-mode,extraArgs[1]=yolo"}, want: []string{"-permission-mode", "permissionMode"}},
		{name: "split permission-mode in extraArgs", extra: []string{"--set", "extraArgs[0]=--permission-mode,extraArgs[1]=yolo"}, want: []string{"--permission-mode", "permissionMode"}},
		{name: "single-dash yolo in extraArgs", extra: []string{"--set", "extraArgs[0]=-yolo"}, want: []string{"-yolo", "permissionMode"}},
		{name: "guardrails in extraArgs", extra: []string{"--set", "extraArgs[0]=--guardrails=off"}, want: []string{"--guardrails=off", "guardrails.disabled"}},
		{name: "split guardrails-model in extraArgs", extra: []string{"--set", "extraArgs[0]=--guardrails-model,extraArgs[1]=checker"}, want: []string{"--guardrails-model", "guardrails.model"}},
		{name: "single-dash guardrails-model in extraArgs", extra: []string{"--set", "extraArgs[0]=-guardrails-model=checker"}, want: []string{"-guardrails-model=checker", "guardrails.model"}},
		{name: "model and disabled", extra: []string{"--set", "guardrails.fromSettings=false,guardrails.model=checker,guardrails.disabled=true"}, want: []string{"guardrails.model", "guardrails.disabled"}},
		{name: "model and fromSettings", extra: []string{"--set", "guardrails.model=checker"}, want: []string{"guardrails.model", "guardrails.fromSettings"}},
		{name: "fromSettings and disabled", extra: []string{"--set", "permissionMode=yolo,guardrails.disabled=true"}, want: []string{"guardrails.fromSettings", "guardrails.disabled"}},
		{name: "auto without a checker", extra: []string{"--set", "guardrails.fromSettings=false"}, want: []string{"permissionMode auto", "guardrails.model", "guardrails.fromSettings", "permissionMode: yolo"}},
		{name: "auto with the kill-switch", extra: []string{"--set", "guardrails.fromSettings=false,guardrails.disabled=true"}, want: []string{"permissionMode auto", "guardrails.disabled", "permissionMode: yolo"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rendered, err := helm(t, append(secureProductionArgs(), tc.extra...)...)
			if err == nil {
				t.Fatalf("render succeeded, want failure:\n%s", rendered)
			}
			for _, w := range tc.want {
				if !strings.Contains(rendered, w) {
					t.Fatalf("render error lacks %q:\n%s", w, rendered)
				}
			}
		})
	}
}
