package app

import (
	"crypto/ecdsa"
	"errors"
	"strings"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/mcpauthority"
	"github.com/stacklok/mecatl/internal/adapter/permconfig"
	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/brokerconfig/brokerconfigtest"
	"github.com/stacklok/mecatl/internal/testutil/identityharness"
)

// The tests in this file build with the identity broker's gateway entries and
// the embedded gateway's signing key. None is parallel: a protected route
// reads an environment variable.

// entryBuild is a build configuration with the identity broker on, the
// protected calendar route with an embedded gateway signing key, and opts'
// configuration file.
func entryBuild(t *testing.T, opts brokerconfigtest.Options) Config {
	t.Helper()
	return Config{
		UseMock: true, NoSoul: true, NoShell: true,
		IdentityBroker: true, MCPAuthority: protectedBrokerAuthorityWithKey(t),
		IdentityBrokerConfigFile: brokerconfigtest.Write(t, opts).Path,
	}
}

// otherAS2Trust is an AS-2 trust in an AS-1 other than any here, so a
// gateway entry may route servers. Builds using it are refused before AS-2
// is constructed, so nothing it names is reached.
func otherAS2Trust() *as1Trust {
	return &as1Trust{Issuer: "https://untrusted-as1.mecatl.test", JWKSURL: "https://untrusted-as1.mecatl.test/jwks"}
}

// wantBuildRefused fails t unless Build refuses cfg with an error wrapping
// want, when set, and containing detail.
func wantBuildRefused(t *testing.T, cfg Config, want error, detail string) {
	t.Helper()
	built, err := buildIsolated(t, t.Context(), cfg)
	if err == nil {
		built.Close()
		t.Fatalf("Build succeeded, want %v", want)
	}
	if (want != nil && !errors.Is(err, want)) || !strings.Contains(err.Error(), detail) {
		t.Fatalf("Build error = %v, want %v containing %q", err, want, detail)
	}
}

// TestBuildRefusesADisagreeingGatewayEntry: an embedded gateway entry must
// name the AS-2 the embedded gateway derives from mcp.broker.callback_url,
// byte for byte, route only the MCP broker's OAuth servers, and have an
// embedded gateway to describe.
func TestBuildRefusesADisagreeingGatewayEntry(t *testing.T) {
	entry := func(edit func(*identitybroker.GatewayEntry)) []identitybroker.GatewayEntry {
		e := embeddedEntry()
		edit(&e[0])
		return e
	}
	for name, tc := range map[string]struct {
		gateways []identitybroker.GatewayEntry
		edit     func(*Config)
		want     error
		detail   string
	}{
		"another issuer": {
			gateways: entry(func(e *identitybroker.GatewayEntry) { e.AS2Issuer = "https://broker.example/v1/mcp/other" }),
			want:     errEmbeddedEntryDisagrees, detail: "as2_issuer",
		},
		"an issuer with a trailing slash": {
			gateways: entry(func(e *identitybroker.GatewayEntry) { e.AS2Issuer += "/" }),
			want:     errEmbeddedEntryDisagrees, detail: "as2_issuer",
		},
		"another token endpoint": {
			gateways: entry(func(e *identitybroker.GatewayEntry) { e.TokenEndpoint = as2TestIssuer + "/token" }),
			want:     errEmbeddedEntryDisagrees, detail: "token_endpoint",
		},
		"another resource": {
			gateways: entry(func(e *identitybroker.GatewayEntry) { e.Resource = as2TestIssuer }),
			want:     errEmbeddedEntryDisagrees, detail: "resource",
		},
		"a server the MCP broker does not route": {
			gateways: embeddedEntry("github"), want: errEmbeddedEntryServerIsNotARoute, detail: `"github"`,
		},
		"a server in another case": {
			gateways: embeddedEntry("Calendar"), want: errEmbeddedEntryServerIsNotARoute, detail: `"Calendar"`,
		},
		"an anonymous server": {
			gateways: embeddedEntry("docs"), want: errEmbeddedEntryServerIsNotARoute, detail: `"docs"`,
			edit: func(cfg *Config) {
				declaration, _ := cfg.MCPAuthority.Broker()
				declaration.Routes = append(declaration.Routes, permconfig.MCPServerProfile{Name: "docs", URL: "https://docs.example/mcp", Auth: permconfig.MCPAuthProfile{Mode: "none"}})
				cfg.MCPAuthority = mcpauthority.NewBroker(declaration)
			},
		},
		"an OAuth server the entry does not route": {
			gateways: embeddedEntry(gatewayTestServer), want: errOAuthRouteOutsideGateway, detail: `"github"`,
			edit: func(cfg *Config) {
				declaration, _ := cfg.MCPAuthority.Broker()
				declaration.Routes = append(declaration.Routes, protectedToolHiveRoute("github"))
				cfg.MCPAuthority = mcpauthority.NewBroker(declaration)
			},
		},
		"no MCP broker": {
			gateways: embeddedEntry(), want: errEmbeddedEntryWithoutEmbeddedGateway,
			edit: func(cfg *Config) { cfg.MCPAuthority = nil },
		},
		"no OAuth route": {
			gateways: embeddedEntry(), want: errEmbeddedEntryWithoutEmbeddedGateway,
			edit: func(cfg *Config) { cfg.MCPAuthority = mcpauthority.NewBroker(mcpauthority.BrokerConfig{}) },
		},
		"a configured MCP broker": {
			gateways: embeddedEntry(), want: errEmbeddedEntryWithoutEmbeddedGateway,
			edit: func(cfg *Config) {
				cfg.MCPAuthority = mcpauthority.NewBroker(mcpauthority.BrokerConfig{CallbackURL: brokerTestCallbackURL})
				cfg.MCPBrokerCaller = unusedBrokerCaller
			},
		},
		"a non-https callback": {
			gateways: embeddedEntry(), want: errEmbeddedEntryWithoutEmbeddedGateway,
			edit: func(cfg *Config) {
				declaration, _ := cfg.MCPAuthority.Broker()
				declaration.CallbackURL = "http://broker.example/oauth/callback"
				cfg.MCPAuthority = mcpauthority.NewBroker(declaration)
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := entryBuild(t, brokerconfigtest.Options{Gateways: tc.gateways})
			cfg.IdentityBrokerAS1 = unusedAS1("https://as1.example")
			cfg.IdentityBrokerAS1.AS2Trust = otherAS2Trust()
			if tc.edit != nil {
				tc.edit(&cfg)
			}
			wantBuildRefused(t, cfg, tc.want, tc.detail)
		})
	}
}

// hostedEntryBuild is entryBuild with a hosted AS-1 upstream of h's IdP and
// its signing key in the configuration file, and AS-2's client at the IdP
// unless noAS2Client. Builds using it here are refused before AS-2 is
// constructed.
func hostedEntryBuild(t *testing.T, h *identityharness.Harness, gateways []identitybroker.GatewayEntry, noAS2Client bool) Config {
	t.Helper()
	cfg := entryBuild(t, brokerconfigtest.Options{HostedAS1: true, Gateways: gateways})
	cfg.IdentityBrokerHostedAS1 = hostedAS1Config(t, h, "https://as1.mecatl.test/as1")
	if !noAS2Client {
		cfg.IdentityBrokerHostedAS1.AS2 = &IdentityBrokerAS2Client{UpstreamClientID: "mecatl-as2"}
	}
	return cfg
}

// TestBuildRefusesGatewayServersAS2DoesNotTrust: an entry routing servers
// needs an AS-1 to issue their calls' ID-JAGs and AS-2 to trust it
// (IdentityBrokerAS1.AS2Trust), which a hosted AS-1 sets from AS-2's client.
func TestBuildRefusesGatewayServersAS2DoesNotTrust(t *testing.T) {
	h := identityharness.New(t)
	servers := embeddedEntry(gatewayTestServer)
	t.Run("no AS-1", func(t *testing.T) {
		wantBuildRefused(t, entryBuild(t, brokerconfigtest.Options{Gateways: servers}), errGatewayServersWithoutAS1, "")
	})
	t.Run("a hosted AS-1 without AS-2's client", func(t *testing.T) {
		wantBuildRefused(t, hostedEntryBuild(t, h, servers, true), errGatewayServersWithoutAS2Trust, "--identity-broker-as2-upstream-client-id")
	})
	t.Run("an AS-1 without AS-2's trust", func(t *testing.T) {
		cfg := entryBuild(t, brokerconfigtest.Options{Gateways: servers})
		cfg.IdentityBrokerAS1 = unusedAS1("https://as1.example")
		wantBuildRefused(t, cfg, errGatewayServersWithoutAS2Trust, "")
	})
	t.Run("an AS-1 without AS-2's trust beside a hosted AS-1 with AS-2's client", func(t *testing.T) {
		// AS-2's client applies to the hosted AS-1, which the broker does not use.
		cfg := hostedEntryBuild(t, h, servers, false)
		cfg.IdentityBrokerAS1 = unusedAS1("https://as1.example")
		wantBuildRefused(t, cfg, errGatewayServersWithoutAS2Trust, "")
	})
}

// TestBuildRefusesAS2SettingsThatWouldDoNothing: AS-2's settings need an
// embedded gateway entry, which sets AS-2 up, and AS-2's client ID, without
// which AS-2 trusts no AS-1.
func TestBuildRefusesAS2SettingsThatWouldDoNothing(t *testing.T) {
	h := identityharness.New(t)
	for name, set := range map[string]func(*IdentityBrokerAS2Client){
		"no setting":             func(*IdentityBrokerAS2Client) {},
		"client ID":              func(c *IdentityBrokerAS2Client) { c.UpstreamClientID = "mecatl-as2" },
		"client secret file":     func(c *IdentityBrokerAS2Client) { c.UpstreamClientSecretFile = "/secrets/as2" },
		"AS-1 CA file":           func(c *IdentityBrokerAS2Client) { c.AS1CAFile = "/ca/as1.pem" },
		"AS-1 private addresses": func(c *IdentityBrokerAS2Client) { c.AS1AllowPrivateAddresses = true },
	} {
		as2 := func() *IdentityBrokerAS2Client {
			c := &IdentityBrokerAS2Client{}
			set(c)
			return c
		}
		t.Run(name+" without an entry", func(t *testing.T) {
			cfg := hostedEntryBuild(t, h, nil, true)
			cfg.MCPAuthority = protectedBrokerAuthority()
			cfg.IdentityBrokerHostedAS1.AS2 = as2()
			wantBuildRefused(t, cfg, errAS2UpstreamWithoutEntry, "--identity-broker-as2-*")
		})
		t.Run(name+" with an injected core", func(t *testing.T) {
			cfg := Config{
				UseMock: true, NoSoul: true, NoShell: true, IdentityBroker: true, identityBrokerCore: newClosableCore(t),
				IdentityBrokerHostedAS1: hostedAS1Config(t, h, "https://as1.mecatl.test/as1"),
			}
			cfg.IdentityBrokerHostedAS1.AS2 = as2()
			wantBuildRefused(t, cfg, errAS2UpstreamWithoutEntry, "")
		})
		if name == "client ID" {
			continue
		}
		t.Run(name+" without the client ID", func(t *testing.T) {
			cfg := hostedEntryBuild(t, h, embeddedEntry(), true)
			cfg.IdentityBrokerHostedAS1.AS2 = as2()
			wantBuildRefused(t, cfg, errAS2UpstreamWithoutClient, "")
		})
	}
}

// TestBuildGatewaySigningKeyRules: the embedded gateway's signing key is
// required with an embedded gateway entry and refused without one, including
// with the identity broker off.
func TestBuildGatewaySigningKeyRules(t *testing.T) {
	t.Run("missing with an entry", func(t *testing.T) {
		cfg := entryBuild(t, brokerconfigtest.Options{Gateways: embeddedEntry()})
		cfg.MCPAuthority = protectedBrokerAuthority()
		wantBuildRefused(t, cfg, errNoAS2SigningKey, "")
	})
	t.Run("without an entry", func(t *testing.T) {
		wantBuildRefused(t, entryBuild(t, brokerconfigtest.Options{}), errAS2SigningKeyWithoutEntry, "")
	})
	t.Run("with the identity broker off", func(t *testing.T) {
		wantBuildRefused(t, Config{UseMock: true, NoSoul: true, NoShell: true, MCPAuthority: protectedBrokerAuthorityWithKey(t)}, errAS2SigningKeyWithoutEntry, "")
	})
	t.Run("with an injected core", func(t *testing.T) {
		cfg := Config{UseMock: true, NoSoul: true, NoShell: true, IdentityBroker: true, identityBrokerCore: newClosableCore(t), MCPAuthority: protectedBrokerAuthorityWithKey(t)}
		wantBuildRefused(t, cfg, errAS2SigningKeyWithoutEntry, "")
	})
	t.Run("unreadable", func(t *testing.T) {
		cfg := entryBuild(t, brokerconfigtest.Options{Gateways: embeddedEntry()})
		declaration, _ := cfg.MCPAuthority.Broker()
		declaration.SigningKeyFile = t.TempDir() + "/absent.pem"
		cfg.MCPAuthority = mcpauthority.NewBroker(declaration)
		wantBuildRefused(t, cfg, nil, "the embedded gateway's signing key")
	})
}

// TestBuildRefusesAGatewaySigningKeyThatIsABrokerKey compares the public
// halves of the embedded gateway's signing key and its fallbacks with every
// identity broker key.
func TestBuildRefusesAGatewaySigningKeyThatIsABrokerKey(t *testing.T) {
	h := identityharness.New(t)
	agentFallback := brokerconfigtest.NewKey(t)
	for name, tc := range map[string]struct {
		hostedAS1 bool
		// key and fallback pick the embedded gateway's signing key and a
		// fallback from the written file; nil picks a new key.
		key, fallback func(brokerconfigtest.Files) string
	}{
		"the agent issuer key":     {key: func(f brokerconfigtest.Files) string { return writeAS2Key(t, f.AgentIssuerKey) }},
		"an agent issuer fallback": {key: func(brokerconfigtest.Files) string { return writeAS2Key(t, agentFallback) }},
		"the broker client key":    {key: func(f brokerconfigtest.Files) string { return writeAS2Key(t, f.BrokerClientKey) }},
		"a fallback that is the broker client key": {
			fallback: func(f brokerconfigtest.Files) string { return writeAS2Key(t, f.BrokerClientKey) },
		},
		"AS-1's signing key":   {hostedAS1: true, key: func(f brokerconfigtest.Files) string { return f.AS1SigningKeyFile }},
		"an AS-1 fallback key": {hostedAS1: true, fallback: func(f brokerconfigtest.Files) string { return f.AS1FallbackKeyFiles[0] }},
	} {
		t.Run(name, func(t *testing.T) {
			opts := brokerconfigtest.Options{Gateways: embeddedEntry(), AgentIssuerFallbackKeys: []*ecdsa.PrivateKey{agentFallback}, HostedAS1: tc.hostedAS1}
			if tc.hostedAS1 {
				opts.AS1Fallbacks = 1
			}
			files := brokerconfigtest.Write(t, opts)
			declaration, _ := protectedBrokerAuthority().Broker()
			declaration.SigningKeyFile = writeAS2Key(t, brokerconfigtest.NewKey(t))
			if tc.key != nil {
				declaration.SigningKeyFile = tc.key(files)
			}
			if tc.fallback != nil {
				declaration.FallbackKeyFiles = []string{tc.fallback(files)}
			}
			cfg := Config{
				UseMock: true, NoSoul: true, NoShell: true, IdentityBroker: true,
				MCPAuthority: mcpauthority.NewBroker(declaration), IdentityBrokerConfigFile: files.Path,
			}
			if tc.hostedAS1 {
				cfg.IdentityBrokerHostedAS1 = hostedAS1Config(t, h, "https://as1.mecatl.test/as1")
			}
			wantBuildRefused(t, cfg, errAS2SigningKeyIsABrokerKey, "")
		})
	}
	// Positive control: a key of its own, with a fallback of its own, starts.
	cfg := entryBuild(t, brokerconfigtest.Options{Gateways: embeddedEntry(), AgentIssuerFallbackKeys: []*ecdsa.PrivateKey{agentFallback}})
	declaration, _ := cfg.MCPAuthority.Broker()
	declaration.FallbackKeyFiles = []string{writeAS2Key(t, brokerconfigtest.NewKey(t))}
	cfg.MCPAuthority = mcpauthority.NewBroker(declaration)
	built, err := buildIsolated(t, t.Context(), cfg)
	if err != nil {
		t.Fatalf("Build with the embedded gateway's own keys: %v", err)
	}
	built.Close()
}
