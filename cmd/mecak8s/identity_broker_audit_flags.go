package main

import "errors"

// checkIdentityBrokerAuditFlags refuses audit file rotation without an audit
// file, and a gateway audit file without the identity broker.
func checkIdentityBrokerAuditFlags(cfg config) error {
	switch {
	case cfg.identityBrokerGatewayAuditFile != "" && !cfg.enableIdentityBroker:
		return errors.New("--identity-broker-gateway-audit-file requires --enable-identity-broker")
	case cfg.identityBrokerAuditFileMaxSize < 0 || cfg.identityBrokerAuditFileMaxBackups < 0:
		return errors.New("--identity-broker-audit-file-max-size and --identity-broker-audit-file-max-backups must not be negative")
	case cfg.identityBrokerAuditFileMaxSize > 1<<20:
		return errors.New("--identity-broker-audit-file-max-size must be at most 1048576 (1 TiB)")
	case (cfg.identityBrokerAuditFileMaxSize != 0 || cfg.identityBrokerAuditFileMaxBackups != 0) && cfg.identityBrokerAuditFile == "":
		return errors.New("--identity-broker-audit-file-max-size and --identity-broker-audit-file-max-backups require --identity-broker-audit-file")
	case cfg.identityBrokerAuditFileMaxBackups != 0 && cfg.identityBrokerAuditFileMaxSize == 0:
		return errors.New("--identity-broker-audit-file-max-backups requires --identity-broker-audit-file-max-size")
	}
	return nil
}
