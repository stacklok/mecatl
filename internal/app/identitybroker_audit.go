package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/stacklok/mecatl/internal/identitybroker"
	"github.com/stacklok/mecatl/internal/identitybroker/adapter/auditsink"
)

// errIdentityBrokerAuditFileWithoutBroker refuses an audit file for an
// identity broker that is off.
var errIdentityBrokerAuditFileWithoutBroker = errors.New("an identity broker audit file (--identity-broker-audit-file) requires the identity broker (--enable-identity-broker)")

// errIdentityBrokerAuditFileNotAbsolute refuses a relative audit file path,
// as every other identity broker file path is.
var errIdentityBrokerAuditFileNotAbsolute = errors.New("the identity broker audit file (--identity-broker-audit-file) must be an absolute path")

// errIdentityBrokerAuditFileNotRegular refuses an audit file that is not a
// regular file, such as /dev/stdout or a FIFO: it cannot be synced, so every
// record would fail, and with it every session open and gateway call.
var errIdentityBrokerAuditFileNotRegular = errors.New("the identity broker audit file (--identity-broker-audit-file) must be a regular file; leave it empty for standard output")

// openIdentityBrokerAudit opens the identity broker's audit destination,
// cfg.IdentityBrokerAuditFile or standard output, and returns the sink the
// broker records through and a function that closes the destination. The
// sink writes each record through toolhive-core's audit logger, recorded at
// this host by the broker of config.
//
// Shortcut: definition-load and agent-instance credential issuance events are not recorded; removed by #2848.
func openIdentityBrokerAudit(cfg Config, config identitybroker.Config) (*auditsink.Sink, func(), error) {
	origin := auditsink.Origin{Replica: auditReplica(), Deployment: config.Audience, TrustDomain: config.TrustDomain}
	if cfg.identityBrokerAuditWriter != nil {
		return auditsink.New(cfg.identityBrokerAuditWriter, origin), func() {}, nil
	}
	if cfg.IdentityBrokerAuditFile == "" {
		// Standard output is a pipe or terminal, which cannot sync, so a
		// record is accepted once written; the log shipper reading it may
		// still lose it (audit.md, "Lossless delivery").
		//
		// Shortcut: until a collector reads a record from standard output, mecak8s can lose it, though not change it, and nothing detects the loss; removed by #2807 (the broker as its own service) for the broker's records, and by #2848 (gap detection) for the loss going unseen.
		return auditsink.New(stdoutWriter{}, origin), func() {}, nil
	}
	if !filepath.IsAbs(cfg.IdentityBrokerAuditFile) {
		return nil, nil, errIdentityBrokerAuditFileNotAbsolute
	}
	path := filepath.Clean(cfg.IdentityBrokerAuditFile)
	// Checked before opening too, since opening a FIFO for writing blocks
	// until something reads it.
	if info, err := os.Stat(path); err == nil && !info.Mode().IsRegular() {
		return nil, nil, errIdentityBrokerAuditFileNotRegular
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, nil, fmt.Errorf("open the identity broker audit file: %w", err)
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, nil, errIdentityBrokerAuditFileNotRegular
	}
	// An *os.File syncs each record before the sink accepts it.
	return auditsink.New(file, origin), func() { _ = file.Close() }, nil
}

// auditReplica is the replica audit records are recorded at: the host,
// which is the pod in Kubernetes. A host whose name cannot be read is
// recorded as unavailable.
func auditReplica() string {
	host, _ := os.Hostname()
	return host
}

// auditWriter is a destination of the identity broker's audit records.
type auditWriter = io.Writer

// stdoutWriter writes to standard output, without the Sync an *os.File
// offers, which fails on a pipe.
type stdoutWriter struct{}

func (stdoutWriter) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
