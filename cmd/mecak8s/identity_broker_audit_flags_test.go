package main

import (
	"slices"
	"strings"
	"testing"
)

// TestIdentityBrokerAuditRotationFlags pins that the audit file's rotation
// and the gateway's own audit file reach the application configuration,
// the size in MiB as bytes, and the combinations startup refuses.
func TestIdentityBrokerAuditRotationFlags(t *testing.T) {
	const audit, gateway = "/var/log/mecatl/audit.jsonl", "/var/log/mecatl/gw.jsonl"
	cfg, err := parseFlags(append(slices.Clone(brokerArgs), "--mock", "--identity-broker-audit-file="+audit,
		"--identity-broker-audit-file-max-size=100", "--identity-broker-audit-file-max-backups=3", "--identity-broker-gateway-audit-file="+gateway))
	if err != nil {
		t.Fatal(err)
	}
	ac := appConfig(cfg, nil, observability{})
	if ac.IdentityBrokerAuditFileMaxBytes != 100<<20 || ac.IdentityBrokerAuditFileMaxBackups != 3 || ac.IdentityBrokerGatewayAuditFile != gateway {
		t.Fatalf("app config = size %d, backups %d, gateway %q; want 100 MiB, 3, %q",
			ac.IdentityBrokerAuditFileMaxBytes, ac.IdentityBrokerAuditFileMaxBackups, ac.IdentityBrokerGatewayAuditFile, gateway)
	}
	for _, tc := range []struct {
		args []string
		want string
	}{
		{append(slices.Clone(brokerArgs), "--identity-broker-audit-file-max-size=10"), "require --identity-broker-audit-file"},
		{append(slices.Clone(brokerArgs), "--identity-broker-audit-file="+audit, "--identity-broker-audit-file-max-backups=2"), "requires --identity-broker-audit-file-max-size"},
		{append(slices.Clone(brokerArgs), "--identity-broker-audit-file="+audit, "--identity-broker-audit-file-max-size=-1"), "must not be negative"},
		{append(slices.Clone(brokerArgs), "--identity-broker-audit-file="+audit, "--identity-broker-audit-file-max-size=2000000"), "at most"},
		{[]string{"--identity-broker-gateway-audit-file=" + gateway}, "requires --enable-identity-broker"},
	} {
		if _, err := parseFlags(append(tc.args, "--mock")); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("parseFlags(%v) = %v, want %q", tc.args, err, tc.want)
		}
	}
}
