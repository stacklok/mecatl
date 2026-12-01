package mecak8s_idbroker

import (
	"bytes"
	"encoding/json"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"sigs.k8s.io/yaml"

	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
)

// The profile's names, ports, and identities live in five files that must
// agree: kind-config.yaml, the chart overlay, dex.yaml, gateway-fixture.yaml,
// and the Taskfile.

type taskfile struct {
	Vars  map[string]string `json:"vars"`
	Tasks map[string]struct {
		Cmds []any `json:"cmds"`
	} `json:"tasks"`
}

type secretKey struct {
	SecretName string `json:"secretName"`
	Key        string `json:"key"`
}

type chartValues struct {
	Service struct {
		Type      string `json:"type"`
		GRPCPort  int    `json:"grpcPort"`
		HTTPPort  int    `json:"httpPort"`
		NodePorts struct {
			GRPC int `json:"grpc"`
			HTTP int `json:"http"`
		} `json:"nodePorts"`
	} `json:"service"`
	OIDC struct {
		Audience string `json:"audience"`
		Resource string `json:"resource"`
	} `json:"oidc"`
	IdentityBroker struct {
		AS1 struct {
			Issuer      string `json:"issuer"`
			TUIClientID string `json:"tuiClientID"`
			Upstream    struct {
				Issuer       string    `json:"issuer"`
				ClientID     string    `json:"clientID"`
				ClientSecret secretKey `json:"clientSecret"`
			} `json:"upstream"`
		} `json:"as1"`
		AS2 struct {
			Upstream struct {
				ClientID     string    `json:"clientID"`
				ClientSecret secretKey `json:"clientSecret"`
			} `json:"upstream"`
		} `json:"as2"`
		Gateways []struct {
			Kind          string   `json:"kind"`
			AS2Issuer     string   `json:"as2Issuer"`
			TokenEndpoint string   `json:"tokenEndpoint"`
			Resource      string   `json:"resource"`
			Servers       []string `json:"servers"`
		} `json:"gateways"`
	} `json:"identityBroker"`
	MCP struct {
		Broker struct {
			CallbackURL string    `json:"callbackURL"`
			SigningKey  secretKey `json:"signingKey"`
		} `json:"broker"`
		Servers []struct {
			Name string `json:"name"`
			URL  string `json:"url"`
			Auth struct {
				OAuth struct {
					Upstream struct {
						OAuth2 struct {
							AuthorizationEndpoint string `json:"authorizationEndpoint"`
							TokenEndpoint         string `json:"tokenEndpoint"`
						} `json:"oauth2"`
					} `json:"upstream"`
					Client struct {
						Preregistered struct {
							ID           string `json:"id"`
							SecretKeyRef struct {
								Name string `json:"name"`
								Key  string `json:"key"`
							} `json:"secretKeyRef"`
						} `json:"preregistered"`
					} `json:"client"`
				} `json:"oauth"`
			} `json:"auth"`
		} `json:"servers"`
	} `json:"mcp"`
}

type dexConfig struct {
	Issuer string `json:"issuer"`
	Web    struct {
		HTTPS string `json:"https"`
	} `json:"web"`
	StaticClients []struct {
		ID            string   `json:"id"`
		SecretEnv     string   `json:"secretEnv"`
		RedirectURIs  []string `json:"redirectURIs"`
		SSOSharedWith []string `json:"ssoSharedWith"`
	} `json:"staticClients"`
}

const valuesFile = "../helm/mecak8s/values-kind-idbroker.yaml"

func readYAML(t *testing.T, path string, into any) {
	t.Helper()
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(body, into); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
}

func loadTaskfile(t *testing.T) taskfile {
	t.Helper()
	var tf taskfile
	readYAML(t, "Taskfile.yml", &tf)
	return tf
}

var templateVar = regexp.MustCompile(`\{\{\.([A-Z0-9_]+)\}\}`)

// taskCommands returns task's shell commands with the Taskfile's vars expanded.
func taskCommands(t *testing.T, tf taskfile, task string) string {
	t.Helper()
	def, ok := tf.Tasks[task]
	if !ok {
		t.Fatalf("Taskfile has no %q task", task)
	}
	var out strings.Builder
	for _, c := range def.Cmds {
		switch c := c.(type) {
		case string:
			out.WriteString(c + "\n")
		case map[string]any:
			if s, ok := c["cmd"].(string); ok {
				out.WriteString(s + "\n")
			}
		}
	}
	return expand(tf, out.String())
}

func expand(tf taskfile, s string) string {
	for range 3 {
		s = templateVar.ReplaceAllStringFunc(s, func(m string) string {
			if v, ok := tf.Vars[templateVar.FindStringSubmatch(m)[1]]; ok {
				return v
			}
			return m
		})
	}
	return s
}

func dexDocs(t *testing.T) (dexConfig, map[string]any, string) {
	t.Helper()
	body, err := os.ReadFile("dex.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cfg dexConfig
	var service map[string]any
	for _, doc := range strings.Split(string(body), "\n---\n") {
		var obj struct {
			Kind string            `json:"kind"`
			Data map[string]string `json:"data"`
		}
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parse dex.yaml: %v", err)
		}
		switch obj.Kind {
		case "ConfigMap":
			if err := yaml.Unmarshal([]byte(obj.Data["config.yaml"]), &cfg); err != nil {
				t.Fatalf("parse Dex config: %v", err)
			}
		case "Service":
			if err := yaml.Unmarshal([]byte(doc), &service); err != nil {
				t.Fatal(err)
			}
		}
	}
	if cfg.Issuer == "" || service == nil {
		t.Fatal("dex.yaml lacks the Dex ConfigMap or Service")
	}
	return cfg, service, string(body)
}

// fixtureDocs returns gateway-fixture.yaml's objects by kind and name.
func fixtureDocs(t *testing.T) map[string]map[string]any {
	t.Helper()
	body, err := os.ReadFile("gateway-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	docs := map[string]map[string]any{}
	for _, doc := range strings.Split(string(body), "\n---\n") {
		var obj map[string]any
		if err := yaml.Unmarshal([]byte(doc), &obj); err != nil {
			t.Fatalf("parse gateway-fixture.yaml: %v", err)
		}
		docs[obj["kind"].(string)+"/"+obj["metadata"].(map[string]any)["name"].(string)] = obj
	}
	for _, want := range []string{"Deployment/gateway-provider", "Service/gateway-provider", "Deployment/gateway-backend", "Service/gateway-backend"} {
		if docs[want] == nil {
			t.Fatalf("gateway-fixture.yaml lacks %s", want)
		}
	}
	return docs
}

// servicePort returns a Service's only port.
func servicePort(t *testing.T, service map[string]any) map[string]any {
	t.Helper()
	ports := service["spec"].(map[string]any)["ports"].([]any)
	if len(ports) != 1 {
		t.Fatalf("Service %v has %d ports, want 1", service["metadata"], len(ports))
	}
	return ports[0].(map[string]any)
}

// containerArgs returns a Deployment's only container's args.
func containerArgs(t *testing.T, deployment map[string]any) []string {
	t.Helper()
	spec := deployment["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	containers := spec["containers"].([]any)
	if len(containers) != 1 {
		t.Fatalf("Deployment %v has %d containers, want 1", deployment["metadata"], len(containers))
	}
	var args []string
	for _, a := range containers[0].(map[string]any)["args"].([]any) {
		args = append(args, a.(string))
	}
	return args
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		t.Fatalf("%q is not an absolute https URL", raw)
	}
	return u
}

// TestPortsAndHostsAgree pins that every host port maps to the NodePort of a
// Service whose port equals the host port, under host names that are the
// in-cluster Service names the certificates and hosts aliases carry.
func TestPortsAndHostsAgree(t *testing.T) {
	tf := loadTaskfile(t)
	var values chartValues
	readYAML(t, valuesFile, &values)
	var kind struct {
		Name  string `json:"name"`
		Nodes []struct {
			Role     string `json:"role"`
			Mappings []struct {
				ContainerPort int    `json:"containerPort"`
				HostPort      int    `json:"hostPort"`
				ListenAddress string `json:"listenAddress"`
			} `json:"extraPortMappings"`
		} `json:"nodes"`
	}
	readYAML(t, "kind-config.yaml", &kind)
	if kind.Name != tf.Vars["CLUSTER"] || tf.Vars["CLUSTER"] != "mecatl-idbroker" || tf.Vars["CONTEXT"] != "kind-mecatl-idbroker" {
		t.Fatalf("cluster names disagree: kind %q, Taskfile %q/%q", kind.Name, tf.Vars["CLUSTER"], tf.Vars["CONTEXT"])
	}
	dex, dexService, _ := dexDocs(t)
	dexPorts := dexService["spec"].(map[string]any)["ports"].([]any)[0].(map[string]any)
	fixture := fixtureDocs(t)
	providerService := fixture["Service/gateway-provider"]
	providerPorts := servicePort(t, providerService)

	want := map[int]int{ // NodePort -> host port
		values.Service.NodePorts.GRPC:            values.Service.GRPCPort,
		values.Service.NodePorts.HTTP:            values.Service.HTTPPort,
		int(dexPorts["nodePort"].(float64)):      int(dexPorts["port"].(float64)),
		int(providerPorts["nodePort"].(float64)): int(providerPorts["port"].(float64)),
	}
	if values.Service.GRPCPort != 18090 || values.Service.HTTPPort != 18091 || dexPorts["port"].(float64) != 5557 || providerPorts["port"].(float64) != 18443 {
		t.Fatalf("Service ports = %d/%d/%v/%v, want 18090/18091/5557/18443", values.Service.GRPCPort, values.Service.HTTPPort, dexPorts["port"], providerPorts["port"])
	}
	if values.Service.Type != "NodePort" || dexService["spec"].(map[string]any)["type"] != "NodePort" || providerService["spec"].(map[string]any)["type"] != "NodePort" {
		t.Fatal("mecak8s, Dex, and gateway-provider Services must be NodePort")
	}
	// The backend has no host port: only mecak8s reaches it.
	if backend := fixture["Service/gateway-backend"]; backend["spec"].(map[string]any)["type"] != nil || servicePort(t, backend)["port"].(float64) != 8443 {
		t.Fatal("gateway-backend must be a ClusterIP Service on 8443")
	}
	var got int
	for _, node := range kind.Nodes {
		for _, m := range node.Mappings {
			got++
			if node.Role != "control-plane" || m.ListenAddress != "127.0.0.1" || want[m.ContainerPort] != m.HostPort {
				t.Errorf("unexpected Kind mapping %+v on %s; want NodePort->host %v on 127.0.0.1", m, node.Role, want)
			}
		}
	}
	if got != len(want) {
		t.Fatalf("Kind has %d port mappings, want %d", got, len(want))
	}

	mecak8sHost, dexHost, providerHost := tf.Vars["MECAK8S_HOST"], tf.Vars["DEX_HOST"], tf.Vars["GATEWAY_PROVIDER_HOST"]
	ns := tf.Vars["NAMESPACE"]
	backendHost := "gateway-backend." + ns + ".svc.cluster.local"
	if mecak8sHost != tf.Vars["RELEASE"]+"-mecak8s."+ns+".svc.cluster.local" || dexHost != "dex."+ns+".svc.cluster.local" || providerHost != "gateway-provider."+ns+".svc.cluster.local" {
		t.Fatalf("host names %q, %q, %q are not the in-cluster Service names in %s", mecak8sHost, dexHost, providerHost, ns)
	}
	if len(values.MCP.Servers) != 1 {
		t.Fatalf("mcp.servers has %d entries, want calendar alone", len(values.MCP.Servers))
	}
	calendar := values.MCP.Servers[0]
	oauth2 := calendar.Auth.OAuth.Upstream.OAuth2
	if oauth2.AuthorizationEndpoint != "https://"+providerHost+":18443/authorize" || oauth2.TokenEndpoint != "https://"+providerHost+":18443/token" {
		t.Errorf("calendar's provider endpoints %q, %q are not at https://%s:18443", oauth2.AuthorizationEndpoint, oauth2.TokenEndpoint, providerHost)
	}
	if calendar.URL != "https://"+backendHost+":8443/mcp" {
		t.Errorf("calendar url = %q, want https://%s:8443/mcp", calendar.URL, backendHost)
	}
	resource := mustURL(t, values.OIDC.Resource)
	if resource.Host != mecak8sHost+":18091" {
		t.Errorf("oidc.resource host = %q, want %s:18091", resource.Host, mecak8sHost)
	}
	if dex.Issuer != values.IdentityBroker.AS1.Upstream.Issuer || mustURL(t, dex.Issuer).Host != dexHost+":5557" {
		t.Errorf("Dex issuer %q, upstream issuer %q, want https://%s:5557", dex.Issuer, values.IdentityBroker.AS1.Upstream.Issuer, dexHost)
	}
	if dex.Web.HTTPS != "0.0.0.0:5557" {
		t.Errorf("Dex listens on %q, want 0.0.0.0:5557", dex.Web.HTTPS)
	}

	certs, err := os.ReadFile("fixture-tls.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"- " + mecak8sHost, "- " + dexHost, "- " + providerHost, "- " + backendHost} {
		if !strings.Contains(string(certs), name) {
			t.Errorf("fixture-tls.yaml has no certificate name %q", name)
		}
	}
	hosts := taskCommands(t, tf, "hosts-add") + taskCommands(t, tf, "hosts-remove")
	for _, want := range []string{
		"for host in " + mecak8sHost + " " + dexHost + " " + providerHost, `127.0.0.1 $host # mecatl-idbroker`, "grep -Fqx", "sudo sh -c", "sudo sed -i.mecatl-idbroker.bak",
		`127\.0\.0\.1 mecak8s-mecak8s\.mecatl-idbroker\.svc\.cluster\.local # mecatl-idbroker$`,
		`127\.0\.0\.1 dex\.mecatl-idbroker\.svc\.cluster\.local # mecatl-idbroker$`,
		`127\.0\.0\.1 gateway-provider\.mecatl-idbroker\.svc\.cluster\.local # mecatl-idbroker$`,
	} {
		if !strings.Contains(hosts, want) {
			t.Errorf("hosts tasks missing %q", want)
		}
	}
	ca := taskCommands(t, tf, "ca-refresh")
	if status := taskCommands(t, tf, "hosts-status"); !strings.Contains(status, "for host in "+mecak8sHost+" "+dexHost+" "+providerHost) {
		t.Errorf("hosts-status does not check every alias:\n%s", status)
	}
	if !strings.Contains(taskCommands(t, tf, "certificate-apply"), "for cert in fixture-ca mecak8s-tls dex-tls gateway-provider-tls gateway-backend-tls; do") {
		t.Error("certificate-apply does not wait for every certificate")
	}
	for _, want := range []string{"wait_port mecak8s-gRPC 18090", "wait_port mecak8s-HTTPS 18091", "wait_port Dex 5557", "wait_port gateway-provider 18443"} {
		if !strings.Contains(ca, want) {
			t.Errorf("ca-refresh missing %q", want)
		}
	}
}

// TestIdentitiesAgree pins AS-1's issuer, audience, and clients across the
// chart overlay, Dex, and the login task.
func TestIdentitiesAgree(t *testing.T) {
	tf := loadTaskfile(t)
	var values chartValues
	readYAML(t, valuesFile, &values)
	as1 := values.IdentityBroker.AS1
	resource := values.OIDC.Resource

	if as1.Issuer != resource+"/as1" {
		t.Errorf("AS-1 issuer %q is not under oidc.resource %q", as1.Issuer, resource)
	}
	// AS-1 accepts only an absolute http(s) URL as the audience.
	if aud := mustURL(t, values.OIDC.Audience); values.OIDC.Audience != resource+"/api" || aud.Path != "/api" {
		t.Errorf("oidc.audience = %q, want %s/api", values.OIDC.Audience, resource)
	}

	// The embedded gateway derives AS-2's issuer, token endpoint, and resource
	// from the callback URL's origin; the gateway entry must match them.
	if values.MCP.Broker.CallbackURL != resource+"/v1/mcp/authorization/callback" {
		t.Errorf("mcp.broker.callbackURL = %q, want under %s", values.MCP.Broker.CallbackURL, resource)
	}
	if len(values.IdentityBroker.Gateways) != 1 {
		t.Fatalf("identityBroker.gateways has %d entries, want 1", len(values.IdentityBroker.Gateways))
	}
	gw := values.IdentityBroker.Gateways[0]
	as2Issuer := resource + "/v1/mcp/broker"
	if gw.Kind != "embedded" || gw.AS2Issuer != as2Issuer || gw.TokenEndpoint != as2Issuer+"/oauth/token" || gw.Resource != as2Issuer+"/mcp" ||
		len(gw.Servers) != 1 || gw.Servers[0] != "calendar" || len(values.MCP.Servers) != 1 || values.MCP.Servers[0].Name != "calendar" {
		t.Errorf("gateway entry %+v does not route calendar through AS-2 at %s", gw, as2Issuer)
	}

	dex, _, dexText := dexDocs(t)
	if len(dex.StaticClients) != 2 {
		t.Fatalf("Dex has %d static clients, want AS-1's and AS-2's", len(dex.StaticClients))
	}
	as2 := values.IdentityBroker.AS2.Upstream
	for i, want := range []struct {
		id, redirect string
		secret       secretKey
	}{
		{as1.Upstream.ClientID, as1.Issuer + "/oauth/callback", as1.Upstream.ClientSecret},
		{as2.ClientID, as2Issuer + "/oauth/callback", as2.ClientSecret},
	} {
		client := dex.StaticClients[i]
		if client.ID != want.id {
			t.Errorf("Dex client %d is %q, want %q", i, client.ID, want.id)
		}
		if len(client.RedirectURIs) != 1 || client.RedirectURIs[0] != want.redirect {
			t.Errorf("Dex client %q redirect URIs = %v, want [%s]", client.ID, client.RedirectURIs, want.redirect)
		}
		// Dex and mecak8s read the client secret from the same generated Secret.
		secretRef := "name: " + client.SecretEnv + "\n              valueFrom:\n                secretKeyRef:\n                  name: " +
			want.secret.SecretName + "\n                  key: " + want.secret.Key
		if client.SecretEnv == "" || !strings.Contains(dexText, secretRef) {
			t.Errorf("Dex does not read client %q's secret from Secret %s/%s", client.ID, want.secret.SecretName, want.secret.Key)
		}
	}
	// AS-1's Dex session signs the user in at AS-2 too.
	if shared := dex.StaticClients[0].SSOSharedWith; len(shared) != 1 || shared[0] != as2.ClientID {
		t.Errorf("Dex client %q ssoSharedWith = %v, want [%s]", dex.StaticClients[0].ID, shared, as2.ClientID)
	}
	if !strings.Contains(dexText, "name: DEX_SESSIONS_ENABLED\n              value: \"true\"") {
		t.Error("Dex does not turn sessions on")
	}

	// The provider's one client is calendar's, with the secret mecak8s mounts.
	fixture := fixtureDocs(t)
	client := values.MCP.Servers[0].Auth.OAuth.Client.Preregistered
	args := strings.Join(containerArgs(t, fixture["Deployment/gateway-provider"]), " ")
	if !strings.Contains(args, "--client-id="+client.ID+" --client-secret-file=/etc/fixture/client-secret") {
		t.Errorf("provider args %q do not register client %q", args, client.ID)
	}
	fixtureText, err := os.ReadFile("gateway-fixture.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if want := "name: " + client.SecretKeyRef.Name + "\n                  items:\n                    - {key: " + client.SecretKeyRef.Key + ", path: client-secret}"; !strings.Contains(string(fixtureText), want) {
		t.Errorf("provider does not read its client secret from Secret %s/%s", client.SecretKeyRef.Name, client.SecretKeyRef.Key)
	}
	secrets := taskCommands(t, tf, "secrets-apply")
	for _, want := range []string{
		"for name in " + as1.Upstream.ClientSecret.SecretName + " " + as2.ClientSecret.SecretName + " " + client.SecretKeyRef.Name + "; do",
		"create secret generic " + values.MCP.Broker.SigningKey.SecretName + " --from-file=" + values.MCP.Broker.SigningKey.Key + "=/dev/stdin",
	} {
		if !strings.Contains(secrets, want) {
			t.Errorf("secrets-apply missing %q", want)
		}
	}

	if tf.Vars["AS1_ISSUER"] != as1.Issuer || tf.Vars["AS1_AUDIENCE"] != values.OIDC.Audience || tf.Vars["TUI_CLIENT"] != as1.TUIClientID {
		t.Fatalf("Taskfile identity %q/%q/%q differs from values %q/%q/%q",
			tf.Vars["AS1_ISSUER"], tf.Vars["AS1_AUDIENCE"], tf.Vars["TUI_CLIENT"], as1.Issuer, values.OIDC.Audience, as1.TUIClientID)
	}
	host := tf.Vars["MECAK8S_HOST"]
	ca := tf.Vars["STATE"] + "/fixture-ca.crt"
	login := taskCommands(t, tf, "login")
	wantLogin := "./bin/mecatui login " + host + ":18090 --issuer " + as1.Issuer + " --client-id " + as1.TUIClientID +
		" --audience " + values.OIDC.Audience + " --tls-ca " + ca + " --private-issuer --scopes openid,profile,offline_access"
	if !strings.Contains(login, wantLogin) {
		t.Errorf("login task does not run\n  %s\ngot:\n%s", wantLogin, login)
	}
	if connect := taskCommands(t, tf, "connect"); !strings.Contains(connect, "./bin/mecatui connect "+host+":18090 --tls --tls-ca "+ca) {
		t.Errorf("connect task does not target %s:18090 with the fixture CA:\n%s", host, connect)
	}
}

// TestTaskfileStaysOnItsCluster pins that every command names the profile's
// own kubeconfig and context, and that no task touches another cluster.
func TestTaskfileStaysOnItsCluster(t *testing.T) {
	body, err := os.ReadFile("Taskfile.yml")
	if err != nil {
		t.Fatal(err)
	}
	text := string(body)
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "#") {
			continue
		}
		if regexp.MustCompile(`(^|[|;'] *|- )kubectl `).MatchString(trimmed) && !strings.Contains(trimmed, "--kubeconfig={{.KUBECONFIG}}") {
			t.Errorf("kubectl without the profile kubeconfig: %s", trimmed)
		}
		if strings.Contains(trimmed, "kubectl --kubeconfig") && !strings.Contains(trimmed, "config current-context") && !strings.Contains(trimmed, "--context={{.CONTEXT}}") {
			t.Errorf("kubectl without the profile context: %s", trimmed)
		}
		if strings.Contains(trimmed, "helm ") && strings.Contains(trimmed, "--kubeconfig") && !strings.Contains(trimmed, "--kube-context={{.CONTEXT}}") {
			t.Errorf("helm without the profile context: %s", trimmed)
		}
		if strings.Contains(trimmed, "kind ") && regexp.MustCompile(`kind (create|delete|load|get kubeconfig)`).MatchString(trimmed) && !strings.Contains(trimmed, "--name={{.CLUSTER}}") {
			t.Errorf("kind command without the profile cluster name: %s", trimmed)
		}
	}
	for _, forbidden := range []string{"mecatl-dev", "toolhive", "stacklok-enterprise", "--from-literal", "port-forward", "0.0.0.0"} {
		if strings.Contains(text, forbidden) {
			t.Errorf("Taskfile mentions %q", forbidden)
		}
	}
	tf := loadTaskfile(t)
	destroy := taskCommands(t, tf, "destroy")
	for _, want := range []string{"kind delete cluster --name=mecatl-idbroker", "rm -rf .scratch/kind/mecatl-idbroker\n"} {
		if !strings.Contains(destroy, want) {
			t.Errorf("destroy missing %q", want)
		}
	}
	if !strings.HasPrefix(tf.Vars["KUBECONFIG"], tf.Vars["STATE"]+"/") || tf.Vars["SETUP_LOCK"] != ".scratch/kind/mecatl-idbroker.setup-lock" {
		t.Errorf("kubeconfig %q or setup lock %q is outside the profile's state", tf.Vars["KUBECONFIG"], tf.Vars["SETUP_LOCK"])
	}
}

// TestBrokerClientKeySetScript runs the key-set script on a key openssl
// generates as secrets-apply does, and has the identity broker's own loader
// accept the pair: the key set must hold the key under its RFC 7638
// thumbprint kid.
func TestBrokerClientKeySetScript(t *testing.T) {
	const script = "deploy/mecak8s-idbroker/broker-client-key-set.sh"
	if secrets := taskCommands(t, loadTaskfile(t), "secrets-apply"); !strings.Contains(secrets, `printf '%s\n' "$key" | `+script) {
		t.Fatalf("secrets-apply does not derive the key set with %s:\n%s", script, secrets)
	}
	if _, err := exec.LookPath("openssl"); err != nil {
		t.Skip("openssl is required to run the key-set script")
	}
	key, err := exec.Command("openssl", "ecparam", "-name", "prime256v1", "-genkey", "-noout").Output()
	if err != nil {
		t.Fatalf("openssl ecparam: %v", err)
	}
	cmd := exec.Command("sh", "broker-client-key-set.sh")
	cmd.Stdin = bytes.NewReader(key)
	keySet, err := cmd.Output()
	if err != nil {
		t.Fatalf("%s: %v", script, err)
	}
	dir := t.TempDir()
	write := func(name string, content []byte) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, content, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	config, err := json.Marshal(map[string]any{
		"trust_domain": "agents.mecatl-idbroker.test", "audience": "https://broker.mecatl-idbroker.test",
		"keys": map[string]any{
			"agent_issuer":  map[string]string{"key_file": brokerconfigtest.WriteKey(t, filepath.Join(dir, "agent.pem"), brokerconfigtest.NewKey(t))},
			"broker_client": map[string]string{"key_file": write("client.pem", key), "key_set_file": write("jwks.json", keySet)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := brokerconfig.Load(write("identity-broker.json", config), brokerconfig.Host{}); err != nil {
		t.Fatalf("the identity broker refuses the script's key set: %v", err)
	}

	// A key of another curve is refused rather than given a wrong key set.
	other, err := exec.Command("openssl", "ecparam", "-name", "secp384r1", "-genkey", "-noout").Output()
	if err != nil {
		t.Fatalf("openssl ecparam: %v", err)
	}
	cmd = exec.Command("sh", "broker-client-key-set.sh")
	cmd.Stdin = bytes.NewReader(other)
	if out, err := cmd.Output(); err == nil {
		t.Fatalf("%s accepted a P-384 key: %s", script, out)
	}

	// An openssl step inside a pipeline that fails or writes nothing fails
	// the script, which writes no key set, rather than a wrong one.
	realOpenSSL, err := exec.LookPath("openssl")
	if err != nil {
		t.Fatal(err)
	}
	for name, fault := range map[string]string{
		"the digest fails":           `[ "$1" = dgst ] && exit 1`,
		"the digest writes nothing":  `[ "$1" = dgst ] && { cat >/dev/null; exit 0; }`,
		"base64 fails":               `[ "$1" = base64 ] && exit 1`,
		"the DER encoding fails":     `[ "$1" = ec ] && [ "${2:-}" = -pubin ] && exit 1`,
		"the DER encoding truncates": `[ "$1" = ec ] && [ "${2:-}" = -pubin ] && { "$REAL_OPENSSL" "$@" | dd bs=1 count=60 2>/dev/null; exit 0; }`,
	} {
		t.Run(name, func(t *testing.T) {
			bin := t.TempDir()
			wrapper := "#!/bin/sh\n" + fault + "\nexec \"$REAL_OPENSSL\" \"$@\"\n"
			if err := os.WriteFile(filepath.Join(bin, "openssl"), []byte(wrapper), 0o700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "broker-client-key-set.sh")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"), "REAL_OPENSSL="+realOpenSSL, "TMPDIR="+t.TempDir())
			cmd.Stdin = bytes.NewReader(key)
			out, err := cmd.Output()
			if err == nil || len(out) != 0 {
				t.Fatalf("%s with a faulty openssl = %v, wrote %q; want a failure and no key set", script, err, out)
			}
		})
	}
}

// TestChartRenders renders the overlay as kind-setup installs it, with the
// mock default and with each real-provider overlay.
func TestChartRenders(t *testing.T) {
	tf := loadTaskfile(t)
	chart := taskCommands(t, tf, "chart-apply")
	for _, want := range []string{
		"--values=deploy/helm/mecak8s/values-kind.yaml --values=deploy/helm/mecak8s/values-kind-idbroker.yaml",
		`if [ -n "${OPENROUTER_API_KEY:-}" ]; then`, "--values=deploy/mecak8s-idbroker/provider-real.yaml",
		`elif [ -n "${ANTHROPIC_API_KEY:-}" ]; then`, "--values=deploy/mecak8s-idbroker/provider-anthropic.yaml --set-string=model={{.MODEL | shellQuote}}",
	} {
		if !strings.Contains(chart, want) {
			t.Errorf("chart-apply missing %q", want)
		}
	}
	if secrets := taskCommands(t, tf, "secrets-apply"); !strings.Contains(secrets, `printf '%s' "$ANTHROPIC_API_KEY" | `) ||
		!strings.Contains(secrets, "create secret generic mecak8s-anthropic --from-file=ANTHROPIC_API_KEY=/dev/stdin") {
		t.Error("secrets-apply does not create the mecak8s-anthropic Secret from standard input")
	}
	if tf.Vars["MODEL"] != `{{.MODEL | default "claude-sonnet-4-6"}}` {
		t.Errorf("MODEL = %q, want an overridable claude-sonnet-4-6 default", tf.Vars["MODEL"])
	}
	if _, err := exec.LookPath("helm"); err != nil {
		t.Skip("helm is required to render the chart")
	}
	render := func(extra ...string) string {
		t.Helper()
		args := append([]string{"template", "mecak8s", ".", "--namespace", tf.Vars["NAMESPACE"], "-f", "values-kind.yaml", "-f", "values-kind-idbroker.yaml"}, extra...)
		cmd := exec.Command("helm", args...)
		cmd.Dir = "../helm/mecak8s"
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("helm %s: %v\n%s", strings.Join(args, " "), err, out)
		}
		return string(out)
	}
	issuer, audience, host := tf.Vars["AS1_ISSUER"], tf.Vars["AS1_AUDIENCE"], tf.Vars["MECAK8S_HOST"]
	mock := render()
	for _, want := range []string{
		"replicas: 1", "type: Recreate", "image: ko.local/mecak8s:idbroker",
		"port: 18090", "nodePort: 30090", "port: 18091", "nodePort: 30091",
		"- --mock", "- --no-shell", "- --enable-identity-broker",
		`"--oidc-issuer=` + issuer + `"`, `"--oidc-audience=` + audience + `"`,
		`"--oidc-resource=https://` + host + `:18091"`, `"--oidc-client-id=mecatui"`,
		`"--oidc-owner-identity=sub_id"`, `"--oidc-accepted-client-ids=mecatui"`,
		`"--identity-broker-as1-issuer=` + issuer + `"`,
		`"--identity-broker-as1-upstream-issuer=https://` + tf.Vars["DEX_HOST"] + `:5557"`,
		`"--identity-broker-as1-upstream-client-id=mecak8s-as1"`,
		"- --identity-broker-config=/etc/mecatl-identity-broker/identity-broker.json",
		`"trust_domain": "agents.mecatl-idbroker.test"`,
		`"key_set_file": "/var/run/secrets/identity-broker/broker-client-key-set/jwks.json"`,
		`path: "as1-signing/signing-key.pem"`,
		`"--identity-broker-as1-upstream-ca-file=/var/run/secrets/as1-upstream-ca/tls.crt"`,
		"- --identity-broker-as1-upstream-allow-private-addresses", `"--identity-broker-subject-claim=sub"`,
		`"--tls-cert=/var/run/secrets/tls/tls.crt"`,
		`"--identity-broker-as2-upstream-client-id=mecak8s-as2"`,
		`"--identity-broker-as2-upstream-client-secret-file=/var/run/secrets/as2-upstream-client-secret/client-secret"`,
		`"--identity-broker-as2-as1-ca-file=/var/run/secrets/as2-as1-ca/tls.crt"`,
		"- --identity-broker-as2-as1-allow-private-addresses",
		`"as2_issuer": "https://` + host + `:18091/v1/mcp/broker"`,
		`callback_url: "https://` + host + `:18091/v1/mcp/authorization/callback"`,
		`signing_key_file: "/var/run/secrets/mcp-broker-signing-key/signing-key/key.pem"`,
		`authorization_endpoint: "https://` + tf.Vars["GATEWAY_PROVIDER_HOST"] + `:18443/authorize"`,
		`ca_file: "/var/run/secrets/mcp-server-ca/calendar/tls.crt"`,
	} {
		if !strings.Contains(mock, want) {
			t.Errorf("rendered profile missing %q", want)
		}
	}
	// No --workspace: the identity broker refuses one beside its key files.
	for _, forbidden := range []string{"--oidc-allow-private-https-issuer", "--oidc-jwks-uri", "OPENROUTER_API_KEY", "ANTHROPIC_API_KEY", "--allow-unsafe", "--workspace"} {
		if strings.Contains(mock, forbidden) {
			t.Errorf("rendered profile contains %q", forbidden)
		}
	}
	withProvider := render("-f", "../../mecak8s-idbroker/provider-real.yaml")
	if strings.Contains(withProvider, "- --mock") || !strings.Contains(withProvider, "--model=openai/gpt-6-sol") || !strings.Contains(withProvider, "name: mecak8s-openrouter") {
		t.Error("real-provider render must drop --mock, pin the model, and project the mecak8s-openrouter Secret")
	}
	anthropic := render("-f", "../../mecak8s-idbroker/provider-anthropic.yaml", "--set-string=model=claude-sonnet-4-6")
	for _, want := range []string{`"--default-provider=anthropic"`, `"--model=claude-sonnet-4-6"`, "name: ANTHROPIC_API_KEY", "name: mecak8s-anthropic"} {
		if !strings.Contains(anthropic, want) {
			t.Errorf("Anthropic render missing %q", want)
		}
	}
	if strings.Contains(anthropic, "- --mock") || strings.Contains(anthropic, "OPENROUTER_API_KEY") {
		t.Error("Anthropic render must drop --mock and project no OpenRouter key")
	}
}
