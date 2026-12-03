package mecak8s_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
)

// gatewayEntryValues adds to the production identity broker profile a
// protected MCP server, an embedded gateway entry for the embedded gateway
// mecak8s derives from its callback URL, and the embedded gateway's signing
// key with a fallback.
const gatewayEntryValues = `
mcp:
  broker:
    callbackURL: https://mecatl.example.com/v1/mcp/authorization/callback
    signingKey:
      secretName: mcp-gateway-signing
      key: key.pem
      fallbacks:
        - {secretName: mcp-gateway-signing-old, key: key.pem}
  servers:
    - name: calendar
      url: https://calendar.example.com/mcp
      auth:
        mode: oauth
        oauth:
          issuer: https://calendar.example.com
          client:
            mode: preregistered
            preregistered:
              id: mecatl
              secretKeyRef: {name: calendar-oauth, key: client-secret}
          scopes: [openid]
          network: {additionalOrigins: [], privateOrigins: [], maxRedirects: 0}
identityBroker:
  gateways:
    - kind: embedded
      as2Issuer: https://mecatl.example.com/v1/mcp/broker
      tokenEndpoint: https://mecatl.example.com/v1/mcp/broker/oauth/token
      resource: https://mecatl.example.com/v1/mcp/broker/mcp
      servers: []
`

// renderGatewayEntry renders the production identity broker profile with
// gatewayEntryValues and then extra values.
func renderGatewayEntry(t *testing.T, extra ...string) (string, error) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gateway-values.yaml")
	if err := os.WriteFile(path, []byte(gatewayEntryValues), 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"template", "ib", ".", "-f", "ci/production-identity-broker-values.yaml", "-f", path}
	for _, value := range extra {
		args = append(args, "--set", value)
	}
	return helm(t, args...)
}

// TestMecak8sHelmChart_GatewayEntryAndSigningKey pins the gateway entry in
// the identity broker's configuration file, which the broker's loader reads,
// and the embedded gateway's signing key, projected read-only to the paths
// settings.yaml names, which the runtime resolver carries to the MCP broker.
func TestMecak8sHelmChart_GatewayEntryAndSigningKey(t *testing.T) {
	rendered, err := renderGatewayEntry(t)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, rendered)
	}
	raw := identityBrokerConfigFromRender(t, rendered)
	var doc struct {
		Gateways []map[string]any `json:"gateways"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("identity-broker.json: %v", err)
	}
	wantEntry := map[string]any{
		"kind": "embedded", "as2_issuer": "https://mecatl.example.com/v1/mcp/broker",
		"token_endpoint": "https://mecatl.example.com/v1/mcp/broker/oauth/token",
		"resource":       "https://mecatl.example.com/v1/mcp/broker/mcp", "servers": []any{},
	}
	if len(doc.Gateways) != 1 || !reflect.DeepEqual(doc.Gateways[0], wantEntry) {
		t.Fatalf("gateways = %v, want [%v]", doc.Gateways, wantEntry)
	}
	// The broker's own loader accepts the rendered entry beside the hosted
	// AS-1, whose issuer is on the same host under another path.
	const dir = "/var/run/secrets/identity-broker/"
	keys := t.TempDir()
	write := func(rel string) string {
		path := filepath.Join(keys, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	client := brokerconfigtest.NewKey(t)
	brokerconfigtest.WriteKey(t, write("agent-issuer/key.pem"), brokerconfigtest.NewKey(t))
	brokerconfigtest.WriteKey(t, write("broker-client/key.pem"), client)
	brokerconfigtest.WriteKeySet(t, write("broker-client-key-set/jwks.json"), client)
	brokerconfigtest.WriteKey(t, write("as1-signing/signing-key.pem"), brokerconfigtest.NewKey(t))
	configFile := filepath.Join(t.TempDir(), "identity-broker.json")
	if err := os.WriteFile(configFile, []byte(strings.ReplaceAll(raw, dir, keys+"/")), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := brokerconfig.Load(configFile, brokerconfig.Host{AS1: true, AS1Issuer: "https://mecatl.example.com/as1"})
	if err != nil {
		t.Fatalf("brokerconfig.Load of the rendered file: %v", err)
	}
	if len(loaded.Gateways) != 1 || loaded.Gateways[0].Kind != identitybroker.GatewayEmbedded || len(loaded.Gateways[0].Servers) != 0 {
		t.Fatalf("loaded gateways = %+v, want the embedded entry routing no servers", loaded.Gateways)
	}

	profile := configMapFromRender(t, rendered, "ib-mecak8s-mcp").Data["settings.yaml"]
	broker, ok := runtimeMCPAuthorityFromConfigMap(t, profile).Broker()
	const keyDir = "/var/run/secrets/mcp-broker-signing-key/"
	if !ok || broker.SigningKeyFile != keyDir+"signing-key/key.pem" || !slices.Equal(broker.FallbackKeyFiles, []string{keyDir + "fallback-0/key.pem"}) {
		t.Fatalf("resolved signing key = %q %v, want the projected paths\n%s", broker.SigningKeyFile, broker.FallbackKeyFiles, profile)
	}
	spec := deploymentFromRender(t, rendered).Spec.Template.Spec
	m := slices.IndexFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == "mcp-broker-signing-key" })
	if m < 0 || !spec.Containers[0].VolumeMounts[m].ReadOnly || spec.Containers[0].VolumeMounts[m].MountPath != strings.TrimSuffix(keyDir, "/") {
		t.Fatalf("the signing key is not mounted read-only at %s: %+v", keyDir, spec.Containers[0].VolumeMounts)
	}
	i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "mcp-broker-signing-key" })
	if i < 0 || spec.Volumes[i].Projected == nil || spec.Volumes[i].Projected.DefaultMode == nil || *spec.Volumes[i].Projected.DefaultMode != 0o440 {
		t.Fatalf("mcp-broker-signing-key is not a 0440 projected volume: %+v", spec.Volumes)
	}
	projected := map[string]string{}
	for _, source := range spec.Volumes[i].Projected.Sources {
		for _, item := range source.Secret.Items {
			projected[item.Path] = source.Secret.Name + "/" + item.Key
		}
	}
	if want := map[string]string{"signing-key/key.pem": "mcp-gateway-signing/key.pem", "fallback-0/key.pem": "mcp-gateway-signing-old/key.pem"}; !reflect.DeepEqual(projected, want) {
		t.Fatalf("projected signing keys = %v, want %v", projected, want)
	}
}

// TestMecak8sHelmChart_IdentityBrokerSettingsAndFallbacksLoad loads a render
// with every setting, both signing keys' fallbacks, the subject claim, and a
// gateway entry through the broker's own loader, so a field the chart and the
// loader name differently, or a fallback path the projection does not
// produce, fails here.
func TestMecak8sHelmChart_IdentityBrokerSettingsAndFallbacksLoad(t *testing.T) {
	rendered, err := renderGatewayEntry(t,
		"identityBroker.settings.idJAGMaxLifetime=8h", "identityBroker.settings.idJAGLifetime=2m",
		"identityBroker.settings.credentialLifetime=30m", "identityBroker.settings.clientAssertionLifetime=45s",
		"identityBroker.settings.clockSkew=10s", "identityBroker.settings.as1RequestTimeout=5s",
		"identityBroker.settings.as2RequestTimeout=20s",
		"identityBroker.keys.agentIssuer.fallbacks[0].secretName=identity-broker-agent-issuer-old",
		"identityBroker.keys.agentIssuer.fallbacks[0].key=public.pem",
		"identityBroker.keys.as1Signing.fallbacks[0].secretName=as1-signing-key-old",
		"identityBroker.keys.as1Signing.fallbacks[0].key=signing-key.pem",
	)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, rendered)
	}
	spec := deploymentFromRender(t, rendered).Spec.Template.Spec
	if !slices.Contains(spec.Containers[0].Args, "--identity-broker-subject-claim=oid") {
		t.Fatalf("args %v lack the subject claim", spec.Containers[0].Args)
	}
	i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == "identity-broker-keys" })
	if i < 0 || spec.Volumes[i].Projected == nil {
		t.Fatalf("no identity-broker-keys projected volume: %+v", spec.Volumes)
	}
	projected := map[string]string{}
	for _, source := range spec.Volumes[i].Projected.Sources {
		for _, item := range source.Secret.Items {
			projected[item.Path] = source.Secret.Name + "/" + item.Key
		}
	}
	for path, want := range map[string]string{
		"agent-issuer-fallback-0/public.pem":     "identity-broker-agent-issuer-old/public.pem",
		"as1-signing-fallback-0/signing-key.pem": "as1-signing-key-old/signing-key.pem",
	} {
		if projected[path] != want {
			t.Fatalf("projected %s = %q, want %q; all: %v", path, projected[path], want, projected)
		}
	}

	// Each projected path holds a real key under a test directory: the agent
	// issuer's fallback as a public key, AS-1's as a private key.
	const dir = "/var/run/secrets/identity-broker/"
	keys := t.TempDir()
	write := func(rel string) string {
		path := filepath.Join(keys, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	client := brokerconfigtest.NewKey(t)
	brokerconfigtest.WriteKey(t, write("agent-issuer/key.pem"), brokerconfigtest.NewKey(t))
	brokerconfigtest.WritePublicKey(t, write("agent-issuer-fallback-0/public.pem"), brokerconfigtest.NewKey(t))
	brokerconfigtest.WriteKey(t, write("broker-client/key.pem"), client)
	brokerconfigtest.WriteKeySet(t, write("broker-client-key-set/jwks.json"), client)
	brokerconfigtest.WriteKey(t, write("as1-signing/signing-key.pem"), brokerconfigtest.NewKey(t))
	brokerconfigtest.WriteKey(t, write("as1-signing-fallback-0/signing-key.pem"), brokerconfigtest.NewKey(t))
	raw := identityBrokerConfigFromRender(t, rendered)
	configFile := filepath.Join(t.TempDir(), "identity-broker.json")
	if err := os.WriteFile(configFile, []byte(strings.ReplaceAll(raw, dir, keys+"/")), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := brokerconfig.Load(configFile, brokerconfig.Host{AS1: true, AS1Issuer: "https://mecatl.example.com/as1"})
	if err != nil {
		t.Fatalf("brokerconfig.Load of the rendered file: %v\n%s", err, raw)
	}
	wantLimits := identitybroker.Limits{
		IDJAGMaxLifetime: 8 * time.Hour, ScheduleGrantMaxLifetime: 7 * 24 * time.Hour, IDJAGLifetime: 2 * time.Minute, ClientAssertionLifetime: 45 * time.Second,
		AS1RequestTimeout: 5 * time.Second, AS2RequestTimeout: 20 * time.Second,
	}
	if loaded.Limits != wantLimits {
		t.Errorf("loaded limits = %+v, want %+v", loaded.Limits, wantLimits)
	}
	if loaded.Config.CredentialLifetime != 30*time.Minute || loaded.Config.ClockSkew != 10*time.Second {
		t.Errorf("loaded credential lifetime %s and clock skew %s, want 30m and 10s", loaded.Config.CredentialLifetime, loaded.Config.ClockSkew)
	}
	// Only counts are printed: the loaded value holds parsed private keys.
	if len(loaded.Keys.AgentIssuerFallbacks) != 1 || len(loaded.AS1FallbackKeyFiles) != 1 || len(loaded.Keys.AS1Signing) != 2 {
		t.Errorf("loaded %d agent issuer fallbacks, %d AS-1 fallback files, %d AS-1 signing keys; want 1, 1, and 2",
			len(loaded.Keys.AgentIssuerFallbacks), len(loaded.AS1FallbackKeyFiles), len(loaded.Keys.AS1Signing))
	}
	if len(loaded.Gateways) != 1 || len(loaded.Gateways[0].Servers) != 0 {
		t.Errorf("loaded %d gateway entries, want the one embedded entry routing no servers", len(loaded.Gateways))
	}
}

// TestMecak8sHelmChart_GatewayEntryWithAS2 pins an entry routing servers,
// which AS-2's trust in the hosted AS-1 allows: the --identity-broker-as2-*
// flags, AS-2's Secrets projected read-only to the paths they name, and the
// broker's loader accepting the rendered entry.
func TestMecak8sHelmChart_GatewayEntryWithAS2(t *testing.T) {
	rendered, err := renderGatewayEntry(t, "identityBroker.gateways[0].servers={calendar}",
		"identityBroker.as2.upstream.clientID=as2",
		"identityBroker.as2.upstream.clientSecret.secretName=as2-upstream", "identityBroker.as2.upstream.clientSecret.key=client-secret",
		"identityBroker.as2.as1.caSecret.secretName=as1-ca", "identityBroker.as2.as1.caSecret.key=ca.crt",
		"identityBroker.as2.as1.allowPrivateAddresses=true",
	)
	if err != nil {
		t.Fatalf("render: %v\n%s", err, rendered)
	}
	spec := deploymentFromRender(t, rendered).Spec.Template.Spec
	for _, want := range []string{
		"--identity-broker-as2-upstream-client-id=as2",
		"--identity-broker-as2-upstream-client-secret-file=/var/run/secrets/as2-upstream-client-secret/client-secret",
		"--identity-broker-as2-as1-ca-file=/var/run/secrets/as2-as1-ca/ca.crt",
		"--identity-broker-as2-as1-allow-private-addresses",
	} {
		if !slices.Contains(spec.Containers[0].Args, want) {
			t.Fatalf("rendered args missing %q: %v", want, spec.Containers[0].Args)
		}
	}
	for volume, secret := range map[string]struct{ name, key string }{"as2-upstream-client-secret": {"as2-upstream", "client-secret"}, "as2-as1-ca": {"as1-ca", "ca.crt"}} {
		i := slices.IndexFunc(spec.Volumes, func(v corev1.Volume) bool { return v.Name == volume })
		if i < 0 || spec.Volumes[i].Secret == nil || spec.Volumes[i].Secret.SecretName != secret.name || len(spec.Volumes[i].Secret.Items) != 1 ||
			spec.Volumes[i].Secret.Items[0].Key != secret.key || spec.Volumes[i].Secret.DefaultMode == nil || *spec.Volumes[i].Secret.DefaultMode != 0o440 {
			t.Fatalf("volume %s does not project %s/%s with mode 0440: %+v", volume, secret.name, secret.key, spec.Volumes)
		}
		m := slices.IndexFunc(spec.Containers[0].VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == volume })
		if m < 0 || !spec.Containers[0].VolumeMounts[m].ReadOnly || spec.Containers[0].VolumeMounts[m].MountPath != "/var/run/secrets/"+volume {
			t.Fatalf("volume %s is not mounted read-only at /var/run/secrets/%s: %+v", volume, volume, spec.Containers[0].VolumeMounts)
		}
	}

	const dir = "/var/run/secrets/identity-broker/"
	keys := t.TempDir()
	write := func(rel string) string {
		path := filepath.Join(keys, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	client := brokerconfigtest.NewKey(t)
	brokerconfigtest.WriteKey(t, write("agent-issuer/key.pem"), brokerconfigtest.NewKey(t))
	brokerconfigtest.WriteKey(t, write("broker-client/key.pem"), client)
	brokerconfigtest.WriteKeySet(t, write("broker-client-key-set/jwks.json"), client)
	brokerconfigtest.WriteKey(t, write("as1-signing/signing-key.pem"), brokerconfigtest.NewKey(t))
	configFile := filepath.Join(t.TempDir(), "identity-broker.json")
	raw := identityBrokerConfigFromRender(t, rendered)
	if err := os.WriteFile(configFile, []byte(strings.ReplaceAll(raw, dir, keys+"/")), 0o600); err != nil {
		t.Fatal(err)
	}
	loaded, err := brokerconfig.Load(configFile, brokerconfig.Host{AS1: true, AS1Issuer: "https://mecatl.example.com/as1"})
	if err != nil {
		t.Fatalf("brokerconfig.Load of the rendered file: %v\n%s", err, raw)
	}
	if len(loaded.Gateways) != 1 || !slices.Equal(loaded.Gateways[0].Servers, []string{"calendar"}) {
		t.Fatalf("loaded gateways = %+v, want the embedded entry routing calendar", loaded.Gateways)
	}
}

// withoutAS1 clears the production identity broker profile's hosted AS-1 and
// what only it needs, keeping OIDC at another issuer.
var withoutAS1 = []string{
	"identityBroker.as1.issuer=", "identityBroker.as1.tuiClientID=", "identityBroker.as1.upstream.issuer=", "identityBroker.as1.upstream.clientID=",
	"identityBroker.as1.upstream.clientSecret.secretName=", "identityBroker.as1.upstream.clientSecret.key=", "identityBroker.subjectClaim=",
	"identityBroker.keys.as1Signing.secretName=", "identityBroker.keys.as1Signing.key=",
	"oidc.issuer=https://idp.example.com", "oidc.clientID=mecatui", "oidc.acceptedClientIDs={mecatui}",
}

// TestMecak8sHelmChart_GatewayEntryRefusals mirrors mecak8s's startup rules
// at render time.
func TestMecak8sHelmChart_GatewayEntryRefusals(t *testing.T) {
	for name, tc := range map[string]struct {
		set  []string
		want string
	}{
		"servers without AS-2's client ID":  {[]string{"identityBroker.gateways[0].servers={calendar}"}, "identityBroker.gateways[0].servers requires identityBroker.as2.upstream.clientID"},
		"servers without AS-1":              {append(withoutAS1, "identityBroker.gateways[0].servers={calendar}"), "identityBroker.gateways[0].servers requires identityBroker.as1.issuer"},
		"AS-2 values without an entry":      {[]string{"identityBroker.as2.upstream.clientID=as2", "identityBroker.gateways=null"}, "identityBroker.as2 values require an identityBroker.gateways entry"},
		"AS-2 values without its client ID": {[]string{"identityBroker.as2.as1.caSecret.secretName=as1-ca", "identityBroker.as2.as1.caSecret.key=ca.crt"}, "identityBroker.as2 values require identityBroker.as2.upstream.clientID"},
		"AS-2 values without AS-1":          {append(withoutAS1, "identityBroker.as2.upstream.clientID=as2"), "identityBroker.as2 values require identityBroker.as1.issuer"},
		"AS-2 private addresses without CA": {[]string{"identityBroker.as2.upstream.clientID=as2", "identityBroker.as2.as1.allowPrivateAddresses=true"}, "identityBroker.as2.as1.allowPrivateAddresses requires identityBroker.as2.as1.caSecret"},
		"AS-2 client secret without a key":  {[]string{"identityBroker.as2.upstream.clientID=as2", "identityBroker.as2.upstream.clientSecret.secretName=as2-upstream"}, "identityBroker.as2.upstream.clientSecret.key is required"},
		"AS-2 CA key without a Secret":      {[]string{"identityBroker.as2.upstream.clientID=as2", "identityBroker.as2.as1.caSecret.key=ca.crt"}, "identityBroker.as2.as1.caSecret.secretName is required"},
		"AS-2 flag also in extraArgs":       {[]string{"extraArgs={--no-shell,--identity-broker-as2-upstream-client-id=as2}"}, `extraArgs entry "--identity-broker-as2-upstream-client-id=as2" sets an identity broker flag`},
		// The AS-2 flags for AS-1's keys carry a digit after their prefix.
		"AS-2 key CA flag in extraArgs":                 {[]string{"extraArgs={--no-shell,--identity-broker-as2-as1-ca-file=/x}"}, `extraArgs entry "--identity-broker-as2-as1-ca-file=/x" sets an identity broker flag`},
		"AS-2 key CA flag in extraArgs, value next":     {[]string{"extraArgs={--no-shell,--identity-broker-as2-as1-ca-file,/x}"}, `extraArgs entry "--identity-broker-as2-as1-ca-file" sets an identity broker flag`},
		"AS-2 private-address flag in extraArgs":        {[]string{"extraArgs={--no-shell,--identity-broker-as2-as1-allow-private-addresses}"}, `extraArgs entry "--identity-broker-as2-as1-allow-private-addresses" sets an identity broker flag`},
		"AS-2 private-address flag in extraArgs, value": {[]string{"extraArgs={--no-shell,-identity-broker-as2-as1-allow-private-addresses=true}"}, `extraArgs entry "-identity-broker-as2-as1-allow-private-addresses=true" sets an identity broker flag`},
		"a server that is not an OAuth route":           {[]string{"identityBroker.gateways[0].servers={github}"}, `"github" is not an mcp.servers name`},
		"an external entry":                             {[]string{"identityBroker.gateways[0].kind=external"}, "external gateways are not supported yet (#2812)"},
		"two entries": {[]string{
			"identityBroker.gateways[1].kind=embedded", "identityBroker.gateways[1].as2Issuer=https://other.example.com/v1/mcp/broker",
			"identityBroker.gateways[1].tokenEndpoint=https://other.example.com/v1/mcp/broker/oauth/token", "identityBroker.gateways[1].resource=https://other.example.com/v1/mcp/broker/mcp",
		}, "at most one entry"},
		"another issuer":         {[]string{"identityBroker.gateways[0].as2Issuer=https://other.example.com/v1/mcp/broker"}, "gateways[0].as2Issuer must be https://mecatl.example.com/v1/mcp/broker"},
		"another token endpoint": {[]string{"identityBroker.gateways[0].tokenEndpoint=https://mecatl.example.com/token"}, "gateways[0].tokenEndpoint must be"},
		"another resource":       {[]string{"identityBroker.gateways[0].resource=https://mecatl.example.com/mcp"}, "gateways[0].resource must be"},
		"AS-1's issuer": {[]string{
			"identityBroker.as1.issuer=https://mecatl.example.com/v1/mcp/broker", "oidc.issuer=",
		}, "must differ from identityBroker.as1.issuer"},
		"AS-1's issuer with the default port and a trailing slash": {[]string{
			"identityBroker.as1.issuer=https://MECATL.example.com:443/v1/mcp/broker/", "oidc.issuer=",
		}, "must differ from identityBroker.as1.issuer"},
		"no signing key":                     {[]string{"mcp.broker.signingKey.secretName=", "mcp.broker.signingKey.key=", "mcp.broker.signingKey.fallbacks=null"}, "identityBroker.gateways requires mcp.broker.signingKey"},
		"a signing key without an entry":     {[]string{"identityBroker.gateways=null"}, "mcp.broker.signingKey requires identityBroker.enabled with an identityBroker.gateways entry"},
		"a signing key that is a broker key": {[]string{"mcp.broker.signingKey.secretName=identity-broker-agent-issuer"}, "name the same Secret key identity-broker-agent-issuer/key.pem"},
		// Without a callback URL no embedded gateway runs; the chart refuses
		// that before the gateway rule, which tests/identity_broker_test.yaml
		// covers.
		"no callback URL":                  {[]string{"mcp.broker.callbackURL="}, "mcp.broker.callbackURL is required with an OAuth MCP server"},
		"a signing key with no Secret":     {[]string{"mcp.broker.signingKey.secretName="}, "mcp.broker.signingKey.secretName is required when mcp.broker.signingKey.key is set"},
		"a signing key Secret with no key": {[]string{"mcp.broker.signingKey.key="}, "mcp.broker.signingKey.key is required when mcp.broker.signingKey.secretName is set"},
		"fallbacks without a signing key":  {[]string{"mcp.broker.signingKey.secretName=", "mcp.broker.signingKey.key="}, "mcp.broker.signingKey.fallbacks requires mcp.broker.signingKey"},
		"a fallback that is a broker key":  {[]string{"mcp.broker.signingKey.fallbacks[0].secretName=identity-broker-agent-issuer"}, "name the same Secret key identity-broker-agent-issuer/key.pem"},
		"an agent issuer fallback that is the signing key": {[]string{
			"identityBroker.keys.agentIssuer.fallbacks[0].secretName=mcp-gateway-signing", "identityBroker.keys.agentIssuer.fallbacks[0].key=key.pem",
		}, "mcp.broker.signingKey and identityBroker.keys.agentIssuer name the same Secret key mcp-gateway-signing/key.pem"},
		"an AS-1 fallback that is a signing key fallback": {[]string{
			"identityBroker.keys.as1Signing.fallbacks[0].secretName=mcp-gateway-signing-old", "identityBroker.keys.as1Signing.fallbacks[0].key=key.pem",
		}, "mcp.broker.signingKey and identityBroker.keys.as1Signing name the same Secret key mcp-gateway-signing-old/key.pem"},
	} {
		t.Run(name, func(t *testing.T) {
			output, err := renderGatewayEntry(t, tc.set...)
			if err == nil || !strings.Contains(output, tc.want) {
				t.Fatalf("render = %v, want failure %q:\n%s", err, tc.want, output)
			}
		})
	}
	// mecak8s compares paths case-sensitively, so an AS-1 issuer whose path
	// differs from AS-2's only in case is a different issuer and renders.
	if output, err := renderGatewayEntry(t, "identityBroker.as1.issuer=https://mecatl.example.com/V1/mcp/broker", "oidc.issuer="); err != nil {
		t.Fatalf("render with AS-1's issuer differing in path case = %v, want success:\n%s", err, output)
	}
	// With the broker off, a signing key fails the render.
	output, err := helm(t, "template", "off", ".", "--set", "mockProvider=true,permissionMode=yolo,redis.local.enabled=true",
		"--set", "mcp.broker.signingKey.secretName=mcp-gateway-signing,mcp.broker.signingKey.key=key.pem")
	if err == nil || !strings.Contains(output, "mcp.broker.signingKey requires identityBroker.enabled") {
		t.Fatalf("render with the broker off = %v, want the signing key refused:\n%s", err, output)
	}
	// With the broker off, a gateway entry fails the render.
	output, err = helm(t, "template", "off", ".", "--set", "mockProvider=true,permissionMode=yolo,redis.local.enabled=true",
		"--set", "identityBroker.gateways[0].kind=embedded,identityBroker.gateways[0].as2Issuer=https://mecatl.example.com/v1/mcp/broker",
		"--set", "identityBroker.gateways[0].tokenEndpoint=https://mecatl.example.com/v1/mcp/broker/oauth/token,identityBroker.gateways[0].resource=https://mecatl.example.com/v1/mcp/broker/mcp")
	if err == nil || !strings.Contains(output, "identityBroker.gateways requires identityBroker.enabled=true") {
		t.Fatalf("render with the broker off = %v, want the gateway entry refused:\n%s", err, output)
	}
}
