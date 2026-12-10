// Package identitybroker is the in-process core of the agent identity broker.
//
// Service is the contract for the whole identity broker: Mecatl calls it, and
// only it, whether the broker runs in process or as its own service. It and
// its types are defined in package contract, and aliased here. Core is
// the broker side of that contract, with the authenticated workload on every
// call; NewInProcess joins the two through an Authenticator. Broker is the
// Core, and package conformance holds the contract tests every implementation
// passes.
//
// New validates explicitly supplied configuration, an ECDSA P-256 (ES256)
// signing capability, and already-loaded definition records, and returns a Broker
// holding an independently owned snapshot of them, and no broker sessions. The
// broker signs agent credentials (JWT-SVIDs) with the signer and verifies them
// itself, for Mecatl's calls and for AS-1. Each agent instance has its own
// identity: an opaque ag_ identifier given when it first registers, and the
// SPIFFE ID spiffe://<trust domain>/agent/<ag_ identifier>. A new instance's
// definition must be one in the snapshot. The snapshot holds only
// definitions the broker loads itself, operator-loaded global definitions and
// system built-ins; repository definitions never enter it.
//
// ClientAssertionSigner mints the client assertions the broker authenticates
// with at AS-1 and AS-2, with the broker client key, separate from the agent
// issuer key; the token-endpoint client is an adapter. With WithAuthServer,
// session open converts the user's access token at AS-1 through that adapter
// into a refresh token the session holds. With WithGateway, AuthorizeCall
// authorizes each MCP gateway call with its own gateway token: it exchanges
// the session's refresh token at AS-1 (IDJAGIssuer) for an ID-JAG, records
// it (Recorder), and redeems it at the gateway's AS-2 (GatewayAuthServer),
// bound with BindGatewayAS2. The package performs no file, environment, or
// network access; source loading and transport belong in adapters that call
// it.
package identitybroker

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"

	"github.com/stacklok/mecatl/internal/identitybroker/contract"
)

// Errors returned by New and DefinitionRecord.Validate. Each returned error
// wraps exactly one of them, so a transport adapter can map failures with
// errors.Is.
var (
	ErrInvalidConfig         = errors.New("identitybroker: invalid configuration")
	ErrInvalidSigner         = errors.New("identitybroker: invalid signer")
	ErrInvalidDefinition     = contract.ErrInvalidDefinition
	ErrConflictingDefinition = errors.New("identitybroker: conflicting definition records")
)

// Broker is the identity broker core. Its startup state is immutable after
// New, except the gateway's AS-2: New binds a non-zero Gateway.AS2,
// BindGatewayAS2 binds one while none is bound, and its unbind removes it, so
// binding again after an unbind works. Its broker sessions are guarded by a
// mutex. Its methods are safe for concurrent use.
type Broker struct {
	config      Config
	definitions map[DefinitionRef]DefinitionRecord
	issuer      credentialIssuer
	// issuerFallbacks are WithAgentIssuerFallbacks' keys, which New adds to
	// issuer.
	issuerFallbacks []crypto.PublicKey
	// as1 converts access tokens at session open; nil when the broker only
	// pairs sessions.
	as1 AuthServer
	// noScheduleGrants is WithoutScheduleGrants: as1 issues no schedule
	// grants, so every schedule setup is refused before it is called.
	noScheduleGrants bool
	// gateway is the gateway calls are authorized through; nil when none is
	// configured, and every call is denied at the server check. There is at
	// most one until #2812 (see WithGateway).
	gateway *Gateway
	// gateways counts WithGateway options, so New refuses a second.
	gateways int
	// as2 is the gateway's bound AS-2; nil while it is unbound, and every
	// call that passes the checks before a grant is UNAVAILABLE.
	as2 atomic.Pointer[as2Binding]
	// idjag obtains each call's ID-JAG at AS-1; set whenever gateway is.
	idjag IDJAGIssuer
	// recorder is the sink of every record; nil records nothing, and is set
	// whenever gateway is.
	recorder Recorder
	// deliveryFailures reports records the sink refused; nil reports none.
	deliveryFailures func(DeliveryFailure)

	sessions *sessionTable
	// schedules holds the schedules' grants.
	schedules scheduleStore
}

// New validates its inputs and returns a ready Broker, or an error wrapping one
// of the package's sentinel errors. Inputs are copied before validation, so
// later caller mutations cannot affect the broker. Records that repeat a
// reference with identical provenance collapse to one; records that repeat a
// reference with different provenance are rejected. An empty definition set
// is valid. New rejects the whole set if any record is invalid; a loader that
// skips bad definitions filters them first with DefinitionRecord.Validate.
//
// The signer must have an ECDSA P-256 public key, the ES256 algorithm that
// JWT-SVID permits. A raw *ecdsa.PrivateKey is copied; any other signer, such
// as a KMS handle, is retained as supplied.
//
// Options add optional collaborators, such as WithAuthServer, and are
// validated after they are applied.
func New(config Config, definitions []DefinitionRecord, signer crypto.Signer, opts ...Option) (*Broker, error) {
	if err := config.Validate(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	signer, pub, err := checkSigner(signer)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSigner, err)
	}
	snapshot, err := snapshotDefinitions(definitions)
	if err != nil {
		return nil, err
	}
	issuer, err := newCredentialIssuer(config, signer, pub)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSigner, err)
	}
	b := &Broker{
		config:      config,
		definitions: snapshot,
		issuer:      issuer,
		sessions:    newSessionTable(config.ClockSkew),
		schedules:   newMemorySchedules(),
	}
	for _, opt := range opts {
		opt(b)
	}
	// Closes and refusals take effect whether or not their record is
	// accepted; their records are sent from a queue, apart from the call.
	b.sessions.queue = newRecordQueue(func(ctx context.Context, rec Record) { _ = b.record(ctx, rec) }, b.dropRecord)
	if err := b.issuer.addFallbacks(b.issuerFallbacks); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidSigner, err)
	}
	if err := b.configureGateway(); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidConfig, err)
	}
	return b, nil
}

// Close sends the records the broker has queued, of closes and refusals,
// until ctx ends, and reports each it could not send by then as a delivery
// failure, returning an error that counts them. A record queued after Close
// is reported as dropped. Call it at shutdown, once calls have stopped; an
// end-to-end test calls it to wait for every record.
//
// Shortcut: records still queued at Close are reported, not kept for a later delivery; removed by #2848 (lossless delivery).
func (b *Broker) Close(ctx context.Context) error {
	return b.sessions.queue.close(ctx)
}

// Definition returns a copy of the loaded record for ref, and whether one
// exists. Mutating the returned record does not affect the broker.
func (b *Broker) Definition(ref DefinitionRef) (DefinitionRecord, bool) {
	rec, ok := b.definitions[ref]
	if !ok {
		return DefinitionRecord{}, false
	}
	return cloneDefinition(rec), true
}

// checkSigner returns the signer the broker keeps, and its P-256 public key.
func checkSigner(signer crypto.Signer) (crypto.Signer, *ecdsa.PublicKey, error) {
	if signer == nil {
		return nil, nil, errors.New("a signer is required")
	}
	// A raw key is caller-owned memory: copy it so caller mutation cannot alter it.
	if key, ok := signer.(*ecdsa.PrivateKey); ok {
		if key == nil {
			return nil, nil, errors.New("a signer is required")
		}
		if key.Curve != elliptic.P256() {
			return nil, nil, errors.New("only ECDSA P-256 (ES256) signers are supported")
		}
		dup, err := copyP256Key(key)
		if err != nil {
			return nil, nil, err
		}
		return dup, &dup.PublicKey, nil
	}
	pub, err := publicKey(signer)
	if err != nil {
		return nil, nil, err
	}
	// The signer's public key is caller-owned memory: copy it, so caller
	// mutation cannot change the key credentials verify against.
	dup, err := copyP256Public(pub)
	if err != nil {
		return nil, nil, fmt.Errorf("only ECDSA P-256 (ES256) signers are supported: %w", err)
	}
	return signer, dup, nil
}

// copyP256Public returns an independent copy of pub, which must be an ECDSA
// P-256 public key.
func copyP256Public(pub crypto.PublicKey) (*ecdsa.PublicKey, error) {
	ecPub, ok := pub.(*ecdsa.PublicKey)
	if !ok || ecPub == nil || ecPub.Curve != elliptic.P256() {
		return nil, fmt.Errorf("public key type %T is not ECDSA P-256", pub)
	}
	point, err := ecPub.Bytes()
	if err != nil {
		return nil, fmt.Errorf("ecdsa public key: %w", err)
	}
	dup, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), point)
	if err != nil {
		return nil, fmt.Errorf("ecdsa public key: %w", err)
	}
	return dup, nil
}

// copyP256Key returns an independent copy of key. The copy derives its public
// key from the private scalar, so a key whose stored public half disagrees is
// rejected rather than silently corrected. A key with missing fields makes the
// standard library panic; that becomes an error.
func copyP256Key(key *ecdsa.PrivateKey) (dup *ecdsa.PrivateKey, err error) {
	defer func() {
		if recover() != nil {
			dup, err = nil, errors.New("ecdsa private key is incomplete")
		}
	}()
	raw, err := key.Bytes()
	if err != nil {
		return nil, fmt.Errorf("ecdsa private key: %w", err)
	}
	dup, err = ecdsa.ParseRawPrivateKey(elliptic.P256(), raw)
	if err != nil {
		return nil, fmt.Errorf("ecdsa private key: %w", err)
	}
	if !dup.PublicKey.Equal(&key.PublicKey) {
		return nil, errors.New("ecdsa public key does not match the private key")
	}
	return dup, nil
}

// publicKey calls signer.Public once, turning a panic from a malformed signer,
// such as a typed nil pointer, into an error.
func publicKey(signer crypto.Signer) (pub crypto.PublicKey, err error) {
	defer func() {
		if recover() != nil {
			pub, err = nil, errors.New("signer panicked reporting its public key")
		}
	}()
	return signer.Public(), nil
}

func snapshotDefinitions(records []DefinitionRecord) (map[DefinitionRef]DefinitionRecord, error) {
	snapshot := make(map[DefinitionRef]DefinitionRecord, len(records))
	for i, rec := range records {
		rec = cloneDefinition(rec)
		if err := rec.Validate(); err != nil {
			return nil, fmt.Errorf("record %d: %w", i, err)
		}
		if existing, ok := snapshot[rec.Ref]; ok {
			if !sameDefinition(existing, rec) {
				return nil, fmt.Errorf("%w: record %d repeats %+v with different provenance or ceiling", ErrConflictingDefinition, i, rec.Ref)
			}
			continue
		}
		snapshot[rec.Ref] = rec
	}
	return snapshot, nil
}

// cloneDefinition returns r with its own copy of its provenance metadata.
func cloneDefinition(r DefinitionRecord) DefinitionRecord {
	r.Provenance.Metadata = maps.Clone(r.Provenance.Metadata)
	return r
}

// sameDefinition reports whether r and o are the same definition record.
func sameDefinition(r, o DefinitionRecord) bool {
	return r.Ref == o.Ref && r.Ceiling.Equal(o.Ceiling) &&
		r.Provenance.Profile == o.Provenance.Profile &&
		r.Provenance.SourceDigest == o.Provenance.SourceDigest &&
		r.Provenance.DefinitionDigest == o.Provenance.DefinitionDigest &&
		maps.Equal(r.Provenance.Metadata, o.Provenance.Metadata)
}
