package format

import (
	"errors"
	"unicode/utf8"
)

// OpaqueProviderData retains adapter-owned bytes without interpreting their
// schema. Adapter, Kind, and Version identify the adapter's payload revision;
// Kind and Version are meaningful only for a specific Adapter. They do not make
// the bytes executable, safe to disclose, or replayable. Data may be nil or
// empty; both encode as equivalent empty bytes. Assignment shares Data; Clone
// detaches it.
//
// Provisional: exact cross-adapter naming and versioning semantics for Adapter,
// Kind, and Version may be revisited as additional adapters adopt this type.
//
//dtogen:validate Validate
//dtogen:include
type OpaqueProviderData struct {
	// Adapter is the required nonempty UTF-8 local adapter identifier that owns
	// Data. It is not a kernel identity, upstream route, or authority.
	Adapter string `cbor:"a"`
	// Kind is the required nonempty UTF-8 adapter-owned payload discriminator.
	// The kernel does not validate or interpret Data.
	Kind string `cbor:"k"`
	// Version is the required positive adapter-defined revision of Kind. It is
	// not the enclosing session payload schema version.
	Version int64 `cbor:"v"`
	// Data is retained opaque adapter-owned payload bytes. Nil and empty are
	// equivalent empty bytes; validation does not inspect their schema or content.
	Data []byte `cbor:"d"`
}

// Validate checks required metadata syntax and version, not Data semantics or an
// adapter's ownership of the declared metadata.
func (v OpaqueProviderData) Validate() error {
	if v.Adapter == "" || v.Kind == "" || !utf8.ValidString(v.Adapter) || !utf8.ValidString(v.Kind) || v.Version <= 0 {
		return errors.New("opaque provider data requires UTF-8 adapter, kind, and positive version")
	}
	return nil
}

// ObservedEvidence retains optional diagnostic observations associated with an
// invocation. Detail is diagnostic context (for example, an adapter-observed
// transport status), whereas an InvocationFailure or RunEnded Explanation is the
// owner's human-readable account of that outcome. Correlation is a safe
// provider-supplied diagnostic identifier for relating observations; it is not a
// session, run, request, or other local identity. ProviderStopReason separately
// retains the provider's stop/finish reason. Nil fields are absent; non-nil empty
// strings are retained. Assignment shares pointers; Clone detaches them.
//
// Callers are responsible for disclosure safety. UTF-8 validation is not
// sanitization and proves neither safety to display nor remote processing, spend,
// execution, or replay.
//
// Provisional: the usefulness and vocabulary of Detail and Correlation may be
// revisited as additional adapters adopt this type.
//
//dtogen:validate Validate
//dtogen:include
type ObservedEvidence struct {
	// Detail is optional UTF-8 diagnostic context observed by the caller or adapter.
	// It is not the owner's Explanation or a provider stop/finish reason.
	Detail *string `cbor:"d,omitempty"`
	// Correlation is an optional UTF-8 safe provider diagnostic identifier. It is
	// not a locally allocated identity and has no identity or ordering semantics.
	Correlation *string `cbor:"c,omitempty"`
}

// Validate checks UTF-8 only; disclosure safety and the relationship to a provider
// observation are supplied by the caller, not this payload-local validator.
func (v ObservedEvidence) Validate() error {
	for _, s := range []*string{v.Detail, v.Correlation} {
		if s != nil && !utf8.ValidString(*s) {
			return errors.New("observed evidence must be UTF-8")
		}
	}
	return nil
}
