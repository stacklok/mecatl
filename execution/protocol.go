package execution

import (
	"github.com/stacklok/mecatl/internal/adapter/kubernetes"
	"github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	executorclient "github.com/stacklok/mecatl/internal/executor/client"
)

type (
	// TLSFiles names mTLS files.
	TLSFiles = client.TLSFiles
	// RequestContextFunc yields RequestContext.
	RequestContextFunc = client.RequestContextFunc
	// Owner identifies a user.
	Owner = kubernetes.Owner
	// EnvironmentRef pins an environment.
	EnvironmentRef = kubernetes.EnvironmentRef
	// RequestContext authorizes a call.
	RequestContext = kubernetes.RequestContext
	// EnsureEnvironmentResponse reports an ensure.
	EnsureEnvironmentResponse = kubernetes.EnsureEnvironmentResponse
	// AttachEnvironmentRequest names an environment.
	AttachEnvironmentRequest = kubernetes.AttachEnvironmentRequest
	// AttachEnvironmentResponse reports an attach.
	AttachEnvironmentResponse = kubernetes.AttachEnvironmentResponse
	// ReferenceRequest names a reference.
	ReferenceRequest = kubernetes.ReferenceRequest
	// RunClaimRequest names a claim.
	RunClaimRequest = kubernetes.RunClaimRequest
	// RunClaim grants a run.
	RunClaim = kubernetes.RunClaim
	// Error is a refusal.
	Error = kubernetes.Error
	// ErrorCode classifies an Error.
	ErrorCode = kubernetes.ErrorCode
)

// Protocol constants.
const (
	CodeInvalidArgument   = kubernetes.CodeInvalidArgument
	CodeUnauthenticated   = kubernetes.CodeUnauthenticated
	CodePermissionDenied  = kubernetes.CodePermissionDenied
	CodeNotFound          = kubernetes.CodeNotFound
	CodeAlreadyExists     = kubernetes.CodeAlreadyExists
	CodeConflict          = kubernetes.CodeConflict
	CodeVersionMismatch   = kubernetes.CodeVersionMismatch
	CodeDirectoryNotEmpty = kubernetes.CodeDirectoryNotEmpty
	CodeNotReady          = kubernetes.CodeNotReady
	CodeExecutorReplacing = kubernetes.CodeExecutorReplacing
	CodeFenceUnknown      = kubernetes.CodeFenceUnknown
	CodeResourceExhausted = kubernetes.CodeResourceExhausted
	CodeInternal          = kubernetes.CodeInternal

	PurposeSession              = kubernetes.PurposeSession
	CapabilityFilesystem        = kubernetes.CapabilityFilesystem
	CapabilityForegroundCommand = kubernetes.CapabilityForegroundCommand
	MinRunTTL                   = kubernetes.MinRunTTL
	MaxRunTTL                   = kubernetes.MaxRunTTL
	DefaultRunTTL               = kubernetes.DefaultRunTTL
	DefaultRenewInterval        = kubernetes.DefaultRenewInterval
)

// Sentinel errors.
var (
	ErrExecutorServicesMissing = client.ErrExecutorServicesMissing
	ErrOutcomeUnknown          = executorclient.ErrOutcomeUnknown
	ErrStorageTimeout          = executorclient.ErrStorageTimeout
	ErrLimitExceeded           = executorclient.ErrLimitExceeded
)
