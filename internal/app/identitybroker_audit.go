package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/stacklok/mecatl/engine/port"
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

// errIdentityBrokerAuditRotationWithoutFile refuses rotation limits for
// audit records that go to standard output.
var errIdentityBrokerAuditRotationWithoutFile = errors.New("identity broker audit file rotation (--identity-broker-audit-file-max-size, --identity-broker-audit-file-max-backups) requires an identity broker audit file (--identity-broker-audit-file)")

// errIdentityBrokerAuditRotationWithoutBroker refuses rotation limits for
// an identity broker that is off.
var errIdentityBrokerAuditRotationWithoutBroker = errors.New("identity broker audit file rotation (--identity-broker-audit-file-max-size, --identity-broker-audit-file-max-backups) requires the identity broker (--enable-identity-broker)")

// errIdentityBrokerAuditBackupsWithoutRotation refuses a count of rotated
// files to keep for a file that never rotates.
var errIdentityBrokerAuditBackupsWithoutRotation = errors.New("the identity broker audit file's rotated files to keep (--identity-broker-audit-file-max-backups) require its rotation size (--identity-broker-audit-file-max-size)")

// errIdentityBrokerAuditRotationNegative refuses negative rotation limits.
var errIdentityBrokerAuditRotationNegative = errors.New("the identity broker audit file's rotation limits (--identity-broker-audit-file-max-size, --identity-broker-audit-file-max-backups) must not be negative")

// errIdentityBrokerGatewayAuditFileWithoutBroker refuses a gateway audit
// file for an identity broker that is off.
var errIdentityBrokerGatewayAuditFileWithoutBroker = errors.New("an identity broker gateway audit file (--identity-broker-gateway-audit-file) requires the identity broker (--enable-identity-broker)")

// errIdentityBrokerGatewayAuditFileNotAbsolute refuses a relative gateway
// audit file path.
var errIdentityBrokerGatewayAuditFileNotAbsolute = errors.New("the identity broker gateway audit file (--identity-broker-gateway-audit-file) must be an absolute path")

// errIdentityBrokerGatewayAuditFileShared refuses a gateway audit file that
// is the broker's own: the broker's rotation would rename the file under the
// gateway, which only reopens it on SIGHUP.
var errIdentityBrokerGatewayAuditFileShared = errors.New("the identity broker gateway audit file (--identity-broker-gateway-audit-file) must not be the identity broker audit file (--identity-broker-audit-file)")

// identityBrokerAudit is the identity broker's audit destination.
type identityBrokerAudit struct {
	// sink is what the broker and mecak8s's own events record through.
	sink *auditsink.Sink
	// close closes the destination.
	close func()
	// reopen asks the audit file to be reopened at its path before the next
	// record; nil for standard output.
	reopen func()
}

// openIdentityBrokerAudit opens the identity broker's audit destination,
// cfg.IdentityBrokerAuditFile or standard output. The sink writes each
// record through toolhive-core's audit logger, recorded at this host by the
// broker of config. The file rotates at cfg.IdentityBrokerAuditFileMaxBytes.
//
// Shortcut: definition-load and agent-instance credential issuance events are not recorded; removed by #2848.
func openIdentityBrokerAudit(cfg Config, config identitybroker.Config) (identityBrokerAudit, error) {
	if err := checkIdentityBrokerAuditFiles(cfg); err != nil {
		return identityBrokerAudit{}, err
	}
	origin := auditsink.Origin{Replica: auditReplica(), Deployment: config.Audience, TrustDomain: config.TrustDomain}
	if cfg.identityBrokerAuditWriter != nil {
		return identityBrokerAudit{sink: auditsink.New(cfg.identityBrokerAuditWriter, origin), close: func() {}}, nil
	}
	if cfg.IdentityBrokerAuditFile == "" {
		// Standard output is a pipe or terminal, which cannot sync, so a
		// record is accepted once written; the log shipper reading it may
		// still lose it (audit.md, "Lossless delivery").
		//
		// Shortcut: until a collector reads a record from standard output, mecak8s can lose it, though not change it, and nothing detects the loss; removed by #2807 (the broker as its own service) for the broker's records, and by #2848 (gap detection) for the loss going unseen.
		return identityBrokerAudit{sink: auditsink.New(stdoutWriter{}, origin), close: func() {}}, nil
	}
	diag := cfg.diag()
	file, err := auditsink.OpenFile(filepath.Clean(cfg.IdentityBrokerAuditFile), auditsink.FileOptions{
		MaxSize:    cfg.IdentityBrokerAuditFileMaxBytes,
		MaxBackups: cfg.IdentityBrokerAuditFileMaxBackups,
		Report: func(err error) {
			diag.Log(context.Background(), port.LevelWarn, "identity broker audit file", "err", err.Error())
		},
	})
	if errors.Is(err, auditsink.ErrNotRegularFile) {
		return identityBrokerAudit{}, fmt.Errorf("%w: %w", errIdentityBrokerAuditFileNotRegular, err)
	}
	if err != nil {
		return identityBrokerAudit{}, fmt.Errorf("open the identity broker audit file: %w", err)
	}
	if err := checkGatewayAuditFileIsNotTheBrokers(cfg, file); err != nil {
		_ = file.Close()
		return identityBrokerAudit{}, err
	}
	// A File syncs each record before the sink accepts it.
	return identityBrokerAudit{sink: auditsink.New(file, origin), close: func() { _ = file.Close() }, reopen: file.Reopen}, nil
}

// reopenIdentityBrokerAudit returns Built.ReopenIdentityBrokerAudit: it
// asks the broker's audit file to be reopened before its next record, then
// reopens the embedded gateway's audit file, reporting to diag a gateway
// file that cannot be reopened. gateway is nil without a bundled MCP broker.
func reopenIdentityBrokerAudit(broker func(), gateway func() error, diag port.Diagnostics) func() {
	return func() {
		broker()
		if gateway == nil {
			return
		}
		if err := gateway(); err != nil {
			diag.Log(context.Background(), port.LevelWarn, "identity broker gateway audit file", "err", err.Error())
		}
	}
}

// checkIdentityBrokerAuditFiles checks the audit file paths and rotation
// limits of an enabled identity broker.
func checkIdentityBrokerAuditFiles(cfg Config) error {
	switch {
	case cfg.IdentityBrokerAuditFileMaxBytes < 0 || cfg.IdentityBrokerAuditFileMaxBackups < 0:
		return errIdentityBrokerAuditRotationNegative
	case cfg.IdentityBrokerAuditFile == "" && (cfg.IdentityBrokerAuditFileMaxBytes != 0 || cfg.IdentityBrokerAuditFileMaxBackups != 0):
		return errIdentityBrokerAuditRotationWithoutFile
	case cfg.IdentityBrokerAuditFileMaxBackups != 0 && cfg.IdentityBrokerAuditFileMaxBytes == 0:
		return errIdentityBrokerAuditBackupsWithoutRotation
	case cfg.IdentityBrokerAuditFile != "" && !filepath.IsAbs(cfg.IdentityBrokerAuditFile):
		return errIdentityBrokerAuditFileNotAbsolute
	case cfg.IdentityBrokerGatewayAuditFile != "" && !filepath.IsAbs(cfg.IdentityBrokerGatewayAuditFile):
		return errIdentityBrokerGatewayAuditFileNotAbsolute
	case cfg.IdentityBrokerAuditFile != "" && filepath.Clean(cfg.IdentityBrokerGatewayAuditFile) == filepath.Clean(cfg.IdentityBrokerAuditFile):
		return errIdentityBrokerGatewayAuditFileShared
	}
	return nil
}

// checkGatewayAuditFileIsNotTheBrokers refuses a gateway audit file that is
// the broker's open file under another name: a symlink or hard link to it,
// or a spelling that differs only in case on a case-insensitive volume.
// checkIdentityBrokerAuditFiles refuses the same path before the file is
// opened.
func checkGatewayAuditFileIsNotTheBrokers(cfg Config, broker *auditsink.File) error {
	gateway := identityBrokerGatewayAuditFile(cfg)
	if gateway == "" {
		return nil
	}
	gatewayInfo, err := os.Stat(gateway)
	if errors.Is(err, os.ErrNotExist) {
		// A gateway file that does not exist yet is not the broker's.
		return nil
	}
	if err != nil {
		return fmt.Errorf("stat the identity broker gateway audit file: %w", err)
	}
	brokerInfo, err := broker.Stat()
	if err != nil {
		return fmt.Errorf("stat the identity broker audit file: %w", err)
	}
	if os.SameFile(gatewayInfo, brokerInfo) {
		return errIdentityBrokerGatewayAuditFileShared
	}
	return nil
}

// identityBrokerGatewayAuditFile returns the file the embedded gateway's
// audit events go to: cfg.IdentityBrokerGatewayAuditFile, else the sibling
// of the identity broker's audit file named <stem>-gateway<ext>, else empty
// for standard output.
func identityBrokerGatewayAuditFile(cfg Config) string {
	if cfg.IdentityBrokerGatewayAuditFile != "" {
		return filepath.Clean(cfg.IdentityBrokerGatewayAuditFile)
	}
	if cfg.IdentityBrokerAuditFile == "" {
		return ""
	}
	path := filepath.Clean(cfg.IdentityBrokerAuditFile)
	ext := filepath.Ext(path)
	return strings.TrimSuffix(path, ext) + "-gateway" + ext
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
