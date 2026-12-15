package identitybroker

import "github.com/stacklok/mecatl/identitybroker/contract"

// The broker's contract lives in package contract, which imports only the
// standard library and golang-jwt/jwt/v5, so a caller can depend on it without
// depending on the broker. The declarations below keep every name it exports,
// except IsToken, resolving here: types and constants are aliases, and
// functions forward.
//
// They are a bridge for the move, not the long-term surface: they give every
// contract name a second spelling. #3192 points callers at package contract;
// before the module's first tag, remove them or record why they stay.

type (
	// AgentRef is contract.AgentRef.
	AgentRef = contract.AgentRef
	// Authorization is contract.Authorization.
	Authorization = contract.Authorization
	// AuthorizeCallRequest is contract.AuthorizeCallRequest.
	AuthorizeCallRequest = contract.AuthorizeCallRequest
	// BeginScheduleSetupRequest is contract.BeginScheduleSetupRequest.
	BeginScheduleSetupRequest = contract.BeginScheduleSetupRequest
	// CancelScheduleSetupRequest is contract.CancelScheduleSetupRequest.
	CancelScheduleSetupRequest = contract.CancelScheduleSetupRequest
	// Ceiling is contract.Ceiling.
	Ceiling = contract.Ceiling
	// CeilingServer is contract.CeilingServer.
	CeilingServer = contract.CeilingServer
	// CloseSessionRequest is contract.CloseSessionRequest.
	CloseSessionRequest = contract.CloseSessionRequest
	// Code is contract.Code.
	Code = contract.Code
	// CompleteScheduleSetupRequest is contract.CompleteScheduleSetupRequest.
	CompleteScheduleSetupRequest = contract.CompleteScheduleSetupRequest
	// CompletedScheduleSetup is contract.CompletedScheduleSetup.
	CompletedScheduleSetup = contract.CompletedScheduleSetup
	// DefinitionRecord is contract.DefinitionRecord.
	DefinitionRecord = contract.DefinitionRecord
	// DefinitionRef is contract.DefinitionRef.
	DefinitionRef = contract.DefinitionRef
	// DefinitionTools is contract.DefinitionTools.
	DefinitionTools = contract.DefinitionTools
	// Digest is contract.Digest.
	Digest = contract.Digest
	// DispatchOutcome is contract.DispatchOutcome.
	DispatchOutcome = contract.DispatchOutcome
	// Error is contract.Error.
	Error = contract.Error
	// FindScheduleRequest is contract.FindScheduleRequest.
	FindScheduleRequest = contract.FindScheduleRequest
	// FindSessionRequest is contract.FindSessionRequest.
	FindSessionRequest = contract.FindSessionRequest
	// ObservedOutcome is contract.ObservedOutcome.
	ObservedOutcome = contract.ObservedOutcome
	// OpenSessionRequest is contract.OpenSessionRequest.
	OpenSessionRequest = contract.OpenSessionRequest
	// Owner is contract.Owner.
	Owner = contract.Owner
	// Provenance is contract.Provenance.
	Provenance = contract.Provenance
	// Reason is contract.Reason.
	Reason = contract.Reason
	// RegisterAgentRequest is contract.RegisterAgentRequest.
	RegisterAgentRequest = contract.RegisterAgentRequest
	// Registration is contract.Registration.
	Registration = contract.Registration
	// ReportCallRequest is contract.ReportCallRequest.
	ReportCallRequest = contract.ReportCallRequest
	// ReportDelegationRequest is contract.ReportDelegationRequest.
	ReportDelegationRequest = contract.ReportDelegationRequest
	// ReportScheduleRunRequest is contract.ReportScheduleRunRequest.
	ReportScheduleRunRequest = contract.ReportScheduleRunRequest
	// RevokeScheduleRequest is contract.RevokeScheduleRequest.
	RevokeScheduleRequest = contract.RevokeScheduleRequest
	// ScheduleDigest is contract.ScheduleDigest.
	ScheduleDigest = contract.ScheduleDigest
	// ScheduleEndCause is contract.ScheduleEndCause.
	ScheduleEndCause = contract.ScheduleEndCause
	// ScheduleGrantView is contract.ScheduleGrantView.
	ScheduleGrantView = contract.ScheduleGrantView
	// ScheduleRunStage is contract.ScheduleRunStage.
	ScheduleRunStage = contract.ScheduleRunStage
	// ScheduleSetup is contract.ScheduleSetup.
	ScheduleSetup = contract.ScheduleSetup
	// ScheduleStatus is contract.ScheduleStatus.
	ScheduleStatus = contract.ScheduleStatus
	// ScheduleTrigger is contract.ScheduleTrigger.
	ScheduleTrigger = contract.ScheduleTrigger
	// Service is contract.Service.
	Service = contract.Service
	// Session is contract.Session.
	Session = contract.Session
	// Token is contract.Token.
	Token = contract.Token
	// ToolList is contract.ToolList.
	ToolList = contract.ToolList
	// ToolListServer is contract.ToolListServer.
	ToolListServer = contract.ToolListServer
	// VerifiedAgent is contract.VerifiedAgent.
	VerifiedAgent = contract.VerifiedAgent
	// VerifyCredentialForOwnerRequest is contract.VerifyCredentialForOwnerRequest.
	VerifyCredentialForOwnerRequest = contract.VerifyCredentialForOwnerRequest
	// VerifyCredentialRequest is contract.VerifyCredentialRequest.
	VerifyCredentialRequest = contract.VerifyCredentialRequest
)

const (
	// BuiltinBranch is contract.BuiltinBranch.
	BuiltinBranch = contract.BuiltinBranch
	// BuiltinExplorer is contract.BuiltinExplorer.
	BuiltinExplorer = contract.BuiltinExplorer
	// BuiltinMain is contract.BuiltinMain.
	BuiltinMain = contract.BuiltinMain
	// BuiltinMember is contract.BuiltinMember.
	BuiltinMember = contract.BuiltinMember
	// CodeAborted is contract.CodeAborted.
	CodeAborted = contract.CodeAborted
	// CodeAlreadyExists is contract.CodeAlreadyExists.
	CodeAlreadyExists = contract.CodeAlreadyExists
	// CodeFailedPrecondition is contract.CodeFailedPrecondition.
	CodeFailedPrecondition = contract.CodeFailedPrecondition
	// CodeInternal is contract.CodeInternal.
	CodeInternal = contract.CodeInternal
	// CodeInvalidArgument is contract.CodeInvalidArgument.
	CodeInvalidArgument = contract.CodeInvalidArgument
	// CodePermissionDenied is contract.CodePermissionDenied.
	CodePermissionDenied = contract.CodePermissionDenied
	// CodeUnauthenticated is contract.CodeUnauthenticated.
	CodeUnauthenticated = contract.CodeUnauthenticated
	// CodeUnavailable is contract.CodeUnavailable.
	CodeUnavailable = contract.CodeUnavailable
	// DigestSHA256 is contract.DigestSHA256.
	DigestSHA256 = contract.DigestSHA256
	// DispatchFailure is contract.DispatchFailure.
	DispatchFailure = contract.DispatchFailure
	// DispatchSuccess is contract.DispatchSuccess.
	DispatchSuccess = contract.DispatchSuccess
	// GatewaySignInTool is contract.GatewaySignInTool.
	GatewaySignInTool = contract.GatewaySignInTool
	// MaxListedServers is contract.MaxListedServers.
	MaxListedServers = contract.MaxListedServers
	// MaxListedToolNameBytes is contract.MaxListedToolNameBytes.
	MaxListedToolNameBytes = contract.MaxListedToolNameBytes
	// MaxListedToolsPerServer is contract.MaxListedToolsPerServer.
	MaxListedToolsPerServer = contract.MaxListedToolsPerServer
	// MaxReportedMissingTools is contract.MaxReportedMissingTools.
	MaxReportedMissingTools = contract.MaxReportedMissingTools
	// MaxSegmentBytes is contract.MaxSegmentBytes.
	MaxSegmentBytes = contract.MaxSegmentBytes
	// MaxToolCallIDBytes is contract.MaxToolCallIDBytes.
	MaxToolCallIDBytes = contract.MaxToolCallIDBytes
	// MethodToolsCall is contract.MethodToolsCall.
	MethodToolsCall = contract.MethodToolsCall
	// MethodToolsList is contract.MethodToolsList.
	MethodToolsList = contract.MethodToolsList
	// ObservedError is contract.ObservedError.
	ObservedError = contract.ObservedError
	// ObservedFailure is contract.ObservedFailure.
	ObservedFailure = contract.ObservedFailure
	// ObservedSuccess is contract.ObservedSuccess.
	ObservedSuccess = contract.ObservedSuccess
	// ObservedUnknown is contract.ObservedUnknown.
	ObservedUnknown = contract.ObservedUnknown
	// ReasonCallEntryMismatch is contract.ReasonCallEntryMismatch.
	ReasonCallEntryMismatch = contract.ReasonCallEntryMismatch
	// ReasonCallEntryMissing is contract.ReasonCallEntryMissing.
	ReasonCallEntryMissing = contract.ReasonCallEntryMissing
	// ReasonConsentRequired is contract.ReasonConsentRequired.
	ReasonConsentRequired = contract.ReasonConsentRequired
	// ReasonDenied is contract.ReasonDenied.
	ReasonDenied = contract.ReasonDenied
	// ReasonNoGrant is contract.ReasonNoGrant.
	ReasonNoGrant = contract.ReasonNoGrant
	// ReasonOwnerActionRequired is contract.ReasonOwnerActionRequired.
	ReasonOwnerActionRequired = contract.ReasonOwnerActionRequired
	// ReasonOwnerMismatch is contract.ReasonOwnerMismatch.
	ReasonOwnerMismatch = contract.ReasonOwnerMismatch
	// ReasonRecordNotAccepted is contract.ReasonRecordNotAccepted.
	ReasonRecordNotAccepted = contract.ReasonRecordNotAccepted
	// ReasonSVIDExpired is contract.ReasonSVIDExpired.
	ReasonSVIDExpired = contract.ReasonSVIDExpired
	// ReasonScheduleEnded is contract.ReasonScheduleEnded.
	ReasonScheduleEnded = contract.ReasonScheduleEnded
	// ReasonSessionClosed is contract.ReasonSessionClosed.
	ReasonSessionClosed = contract.ReasonSessionClosed
	// ReasonSessionOwned is contract.ReasonSessionOwned.
	ReasonSessionOwned = contract.ReasonSessionOwned
	// ReasonSetupRequired is contract.ReasonSetupRequired.
	ReasonSetupRequired = contract.ReasonSetupRequired
	// ReasonSignedOut is contract.ReasonSignedOut.
	ReasonSignedOut = contract.ReasonSignedOut
	// ReasonSubjectInvalid is contract.ReasonSubjectInvalid.
	ReasonSubjectInvalid = contract.ReasonSubjectInvalid
	// ReasonSubjectUnknown is contract.ReasonSubjectUnknown.
	ReasonSubjectUnknown = contract.ReasonSubjectUnknown
	// ReasonTokenUsed is contract.ReasonTokenUsed.
	ReasonTokenUsed = contract.ReasonTokenUsed
	// ReasonUpstreamRevoked is contract.ReasonUpstreamRevoked.
	ReasonUpstreamRevoked = contract.ReasonUpstreamRevoked
	// ScheduleEndAS1Revoked is contract.ScheduleEndAS1Revoked.
	ScheduleEndAS1Revoked = contract.ScheduleEndAS1Revoked
	// ScheduleEndChanged is contract.ScheduleEndChanged.
	ScheduleEndChanged = contract.ScheduleEndChanged
	// ScheduleEndDeleted is contract.ScheduleEndDeleted.
	ScheduleEndDeleted = contract.ScheduleEndDeleted
	// ScheduleEndHorizonReached is contract.ScheduleEndHorizonReached.
	ScheduleEndHorizonReached = contract.ScheduleEndHorizonReached
	// ScheduleEndOwnerRevoked is contract.ScheduleEndOwnerRevoked.
	ScheduleEndOwnerRevoked = contract.ScheduleEndOwnerRevoked
	// ScheduleRunCall is contract.ScheduleRunCall.
	ScheduleRunCall = contract.ScheduleRunCall
	// ScheduleRunListing is contract.ScheduleRunListing.
	ScheduleRunListing = contract.ScheduleRunListing
	// ScheduleTriggerManual is contract.ScheduleTriggerManual.
	ScheduleTriggerManual = contract.ScheduleTriggerManual
	// ScheduleTriggerTimer is contract.ScheduleTriggerTimer.
	ScheduleTriggerTimer = contract.ScheduleTriggerTimer
	// SourceGlobal is contract.SourceGlobal.
	SourceGlobal = contract.SourceGlobal
	// SourceSystem is contract.SourceSystem.
	SourceSystem = contract.SourceSystem
)

// NewCeiling is contract.NewCeiling.
func NewCeiling(servers ...CeilingServer) Ceiling { return contract.NewCeiling(servers...) }

// NewToolList is contract.NewToolList.
func NewToolList(servers ...ToolListServer) ToolList { return contract.NewToolList(servers...) }

// NewError is contract.NewError.
func NewError(code Code, reason Reason, detail string) *Error {
	return contract.NewError(code, reason, detail)
}

// ReasonError is contract.ReasonError.
func ReasonError(reason Reason, detail string) *Error { return contract.ReasonError(reason, detail) }

// NewToken is contract.NewToken.
func NewToken(value string) Token { return contract.NewToken(value) }

// ValidToolCallID is contract.ValidToolCallID.
func ValidToolCallID(id string) bool { return contract.ValidToolCallID(id) }

// ValidateTrustDomain is contract.ValidateTrustDomain.
func ValidateTrustDomain(td string) error { return contract.ValidateTrustDomain(td) }

// CheckRegistration is contract.CheckRegistration.
func CheckRegistration(reg Registration) error { return contract.CheckRegistration(reg) }
