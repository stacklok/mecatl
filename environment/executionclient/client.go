// Package executionclient implements the mTLS client of an independently deployed
// execution provider, such as mecatl-execution-provider on Kubernetes. Provider
// and client pairing: COMPATIBILITY.md.
//
//nolint:revive // Protocol methods are intentionally explicit across host boundaries.
package executionclient

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	grpccredentials "google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/stacklok/mecatl/environment/executionclient/executionenv"
	executionv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/execution/v1"
	executorv1 "github.com/stacklok/mecatl/environment/executionclient/gen/mecatl/executor/v1"
)

const remoteRoot = "/workspace"

// TLSFiles names a complete mTLS projection. ServerName explicitly pins the
// verified DNS identity when the dial address is a local port-forward; empty
// uses the endpoint hostname for TLS verification.
type TLSFiles struct{ CA, Cert, Key, ServerName string }

// LoadTLSConfig loads provider trust and client identity from a complete projection.
func LoadTLSConfig(files TLSFiles) (*tls.Config, error) {
	cfg, _, err := loadTLSMaterial(files)
	return cfg, err
}

func loadTLSMaterial(files TLSFiles) (*tls.Config, [32]byte, error) {
	var digest [32]byte
	if files.CA == "" || files.Cert == "" || files.Key == "" {
		return nil, digest, errors.New("execution client: CA, certificate, and key are required")
	}
	ca, err := os.ReadFile(files.CA)
	if err != nil {
		return nil, digest, fmt.Errorf("execution client: load CA: %w", err)
	}
	certPEM, err := os.ReadFile(files.Cert)
	if err != nil {
		return nil, digest, fmt.Errorf("execution client: load certificate: %w", err)
	}
	keyPEM, err := os.ReadFile(files.Key)
	if err != nil {
		return nil, digest, fmt.Errorf("execution client: load key: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(ca) {
		return nil, digest, errors.New("execution client: CA contains no certificates")
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, digest, fmt.Errorf("execution client: load client identity: %w", err)
	}
	leaf, err := x509.ParseCertificate(cert.Certificate[0])
	if err != nil || time.Now().Before(leaf.NotBefore) || !time.Now().Before(leaf.NotAfter) || !clientAuthUsage(leaf.ExtKeyUsage) {
		return nil, digest, errors.New("execution client: client certificate is not valid for client authentication")
	}
	cert.Leaf = leaf
	h := sha256.New()
	for _, part := range [][]byte{ca, certPEM, keyPEM} {
		_, _ = h.Write([]byte{0})
		_, _ = h.Write(part)
	}
	copy(digest[:], h.Sum(nil))
	return &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: pool, Certificates: []tls.Certificate{cert}, ServerName: files.ServerName}, digest, nil
}

func clientAuthUsage(usages []x509.ExtKeyUsage) bool {
	for _, usage := range usages {
		if usage == x509.ExtKeyUsageClientAuth || usage == x509.ExtKeyUsageAny {
			return true
		}
	}
	return false
}

// Client is a bounded client for the private execution-provider gRPC API.
type Client struct {
	conn     atomic.Pointer[grpc.ClientConn]
	rpc      executionv1.ExecutionProviderServiceClient
	mu       sync.Mutex
	active   map[*grpc.ClientConn]int
	retired  map[*grpc.ClientConn]*time.Timer
	files    TLSFiles
	endpoint string
	material [32]byte
	identity string
	trust    *x509.CertPool
	expires  time.Time
	closed   bool
}

func (c *Client) acquire() (*grpc.ClientConn, func(), error) {
	c.mu.Lock()
	conn := c.conn.Load()
	if conn == nil {
		c.mu.Unlock()
		return nil, nil, status.Error(codes.Unavailable, "execution client: TLS material unavailable")
	}
	if c.active == nil {
		c.active = make(map[*grpc.ClientConn]int)
	}
	c.active[conn]++
	c.mu.Unlock()
	return conn, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.active[conn]--
		if c.active[conn] == 0 {
			delete(c.active, conn)
			if timer, ok := c.retired[conn]; ok {
				timer.Stop()
				delete(c.retired, conn)
				_ = conn.Close()
			}
		}
	}, nil
}

// Invoke pins the transport for the complete RPC, including its terminal reply.
func (c *Client) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	conn, release, err := c.acquire()
	if err != nil {
		return err
	}
	defer release()
	return conn.Invoke(ctx, method, args, reply, opts...)
}

func (c *Client) NewStream(ctx context.Context, desc *grpc.StreamDesc, method string, opts ...grpc.CallOption) (grpc.ClientStream, error) {
	conn, release, err := c.acquire()
	if err != nil {
		return nil, err
	}
	stream, err := conn.NewStream(ctx, desc, method, opts...)
	if err != nil {
		release()
		return nil, err
	}
	pinned := &pinnedStream{ClientStream: stream, release: release, done: make(chan struct{})}
	go func() {
		select {
		case <-stream.Context().Done():
			pinned.finish()
		case <-pinned.done:
		}
	}()
	return pinned, nil
}

type pinnedStream struct {
	grpc.ClientStream
	release func()
	once    sync.Once
	done    chan struct{}
}

func (s *pinnedStream) finish() {
	s.once.Do(func() { s.release(); close(s.done) })
}

func (s *pinnedStream) RecvMsg(m any) error {
	err := s.ClientStream.RecvMsg(m)
	if err != nil {
		s.finish()
	}
	return err
}

func (s *pinnedStream) SendMsg(m any) error {
	err := s.ClientStream.SendMsg(m)
	if err != nil {
		s.finish()
	}
	return err
}

// New constructs a production mTLS execution-provider client. Endpoint is a
// plain host:port authority; URI schemes and alternate resolvers are rejected.
func New(endpoint string, tlsConfig *tls.Config) (*Client, error) {
	if strings.Contains(endpoint, "://") || strings.ContainsAny(endpoint, "/?#@") {
		return nil, errors.New("execution client: endpoint must be host:port")
	}
	host, port, err := net.SplitHostPort(endpoint)
	if err != nil || host == "" || port == "" {
		return nil, errors.New("execution client: endpoint must be host:port")
	}
	if tlsConfig == nil || len(tlsConfig.Certificates) == 0 || tlsConfig.RootCAs == nil {
		return nil, errors.New("execution client: production mTLS configuration is required")
	}
	cfg := tlsConfig.Clone()
	if cfg.MinVersion < tls.VersionTLS13 {
		cfg.MinVersion = tls.VersionTLS13
	}
	conn, err := dial(endpoint, cfg)
	if err != nil {
		return nil, err
	}
	leaf := cfg.Certificates[0].Leaf
	if leaf == nil {
		leaf, err = x509.ParseCertificate(cfg.Certificates[0].Certificate[0])
		if err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("execution client: parse client certificate: %w", err)
		}
	}
	c := &Client{trust: cfg.RootCAs, expires: leaf.NotAfter}
	if len(leaf.URIs) == 1 {
		c.identity = leaf.URIs[0].String()
	}
	c.conn.Store(conn)
	c.rpc = executionv1.NewExecutionProviderServiceClient(c)
	return c, nil
}

// NewWithRPC returns a client whose provider calls go to rpc. It has no
// transport, so file and command calls fail as unavailable.
func NewWithRPC(rpc executionv1.ExecutionProviderServiceClient) *Client {
	return &Client{rpc: rpc}
}

func dial(endpoint string, cfg *tls.Config) (*grpc.ClientConn, error) {
	conn, err := grpc.NewClient(endpoint,
		grpc.WithTransportCredentials(grpccredentials.NewTLS(cfg)),
		grpc.WithDisableRetry(),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(executionenv.MaxMessageBytes), grpc.MaxCallSendMsgSize(executionenv.MaxMessageBytes)),
	)
	if err != nil {
		return nil, fmt.Errorf("execution client: new client: %w", err)
	}
	return conn, nil
}

// NewWithTLSFiles owns a reloadable connection; invalid material withdraws
// active authority instead of allowing a stale channel to continue.
func NewWithTLSFiles(endpoint string, files TLSFiles) (*Client, error) {
	cfg, digest, err := loadTLSMaterial(files)
	if err != nil {
		return nil, err
	}
	c, err := New(endpoint, cfg)
	if err != nil {
		return nil, err
	}
	c.files, c.endpoint, c.material = files, endpoint, digest
	return c, nil
}

func projectedGeneration(files TLSFiles) string {
	if filepath.Dir(files.Cert) != filepath.Dir(files.Key) {
		return ""
	}
	generation, _ := os.Readlink(filepath.Join(filepath.Dir(files.Cert), "..data"))
	return generation
}

// ReloadTLS publishes a complete, stable identity/trust bundle. Only same-identity
// renewal under unchanged trust may drain existing RPCs; withdrawal closes them.
//
//nolint:gocyclo // Projection validation and connection swap must remain one locked transition.
func (c *Client) ReloadTLS() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || c.endpoint == "" {
		return errors.New("execution client: reload is unavailable")
	}
	var cfg *tls.Config
	var digest [32]byte
	var err error
	projectionChanging := false
	// Kubernetes ..data projections can switch between two individual reads.
	// Require two consecutive valid identical bundles before publishing either.
	for i := 0; i < 3; i++ {
		projectionChanging = false
		before := projectedGeneration(c.files)
		cfg, digest, err = loadTLSMaterial(c.files)
		after := projectedGeneration(c.files)
		if before != after && before != "" {
			projectionChanging = true
			err = errors.New("execution client: TLS projection switched during read")
		} else if err == nil {
			_, next, nextErr := loadTLSMaterial(c.files)
			if projectedGeneration(c.files) != after && after != "" {
				projectionChanging = true
				err = errors.New("execution client: TLS projection switched during validation")
			} else if nextErr == nil && next == digest {
				break
			} else {
				err = nextErr
				if err == nil {
					err = errors.New("execution client: TLS projection changed during read")
				}
			}
		}
		if i < 2 {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if err != nil && projectionChanging && c.conn.Load() != nil && time.Now().Before(c.expires) {
		return err
	}
	if err == nil && c.conn.Load() != nil && digest == c.material {
		if !time.Now().Before(c.expires) {
			c.withdraw()
			return errors.New("execution client: client certificate expired")
		}
		return nil
	}
	if err != nil {
		c.withdraw()
		return err
	}
	conn, err := dial(c.endpoint, cfg)
	if err != nil {
		c.withdraw()
		return err
	}
	leaf := cfg.Certificates[0].Leaf
	identity := ""
	if len(leaf.URIs) == 1 {
		identity = leaf.URIs[0].String()
	}
	drain := identity != "" && identity == c.identity && c.trust != nil && c.trust.Equal(cfg.RootCAs) && time.Now().Before(c.expires)
	old := c.conn.Swap(conn)
	if old != nil {
		if drain && c.active[old] > 0 {
			if c.retired == nil {
				c.retired = make(map[*grpc.ClientConn]*time.Timer)
			}
			c.retired[old] = time.AfterFunc(time.Until(c.expires), func() {
				c.mu.Lock()
				defer c.mu.Unlock()
				if _, ok := c.retired[old]; ok {
					delete(c.retired, old)
					_ = old.Close()
				}
			})
		} else {
			_ = old.Close()
		}
	}
	if !drain {
		c.closeRetired()
	}
	c.material, c.identity, c.trust, c.expires = digest, identity, cfg.RootCAs, leaf.NotAfter
	return nil
}

// withdraw and closeRetired require c.mu.
func (c *Client) withdraw() {
	if old := c.conn.Swap(nil); old != nil {
		_ = old.Close()
	}
	c.closeRetired()
}

func (c *Client) closeRetired() {
	for conn, timer := range c.retired {
		timer.Stop()
		_ = conn.Close()
		delete(c.retired, conn)
	}
}

// RunTLSReload checks projected credentials until shutdown; renewal is not
// independent of security-policy publication.
func (c *Client) RunTLSReload(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = c.ReloadTLS()
		}
	}
}

// Close releases the provider connection.
func (c *Client) Close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	c.withdraw()
}

func (c *Client) EnsureTemplate(ctx context.Context, binding, id, revision string, owner executionenv.Owner, operationID string) (executionenv.EnsureEnvironmentResponse, error) {
	return c.EnsureTemplateCapabilities(ctx, binding, id, revision, owner, operationID, nil)
}

// EnsureTemplateCapabilities is EnsureTemplate with a capability request. A
// refusal keeps the provider's message, which the provider limits to safe text.
func (c *Client) EnsureTemplateCapabilities(
	ctx context.Context,
	binding string,
	id string,
	revision string,
	owner executionenv.Owner,
	operationID string,
	capabilities []string,
) (executionenv.EnsureEnvironmentResponse, error) {
	v, err := c.rpc.EnsureTemplate(ctx, &executionv1.EnsureTemplateRequest{
		BindingId:    binding,
		Template:     &executionv1.TemplateSelector{Id: id, Revision: revision},
		Owner:        ownerToProto(owner),
		OperationId:  operationID,
		Capabilities: capabilities,
	})
	if err != nil {
		return executionenv.EnsureEnvironmentResponse{}, decodeAdmissionError(ctx, err)
	}
	return ensureFromProto(v)
}

func decodeAdmissionError(ctx context.Context, err error) error {
	decoded := decodeError(ctx, err)
	var remote *executionenv.Error
	if !errors.As(decoded, &remote) {
		return decoded
	}
	switch remote.Code {
	case executionenv.CodeInvalidArgument,
		executionenv.CodePermissionDenied,
		executionenv.CodeConflict:
	default:
		return decoded
	}
	message := status.Convert(err).Message()
	if message == GenericProviderMessage || len(message) > 256 || !utf8.ValidString(message) ||
		strings.IndexFunc(message, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		return decoded
	}
	return &executionenv.Error{Code: remote.Code, Message: message}
}

// ListExecutionTemplates returns only operator-authorized display projections.
func (c *Client) ListExecutionTemplates(ctx context.Context) (*executionv1.ListExecutionTemplatesResponse, error) {
	v, err := c.rpc.ListExecutionTemplates(ctx, &executionv1.ListExecutionTemplatesRequest{})
	return v, decodeError(ctx, err)
}

// ValidateTemplate checks an exact eligible revision without allocation.
func (c *Client) ValidateTemplate(ctx context.Context, id, revision string) (*executionv1.ValidateTemplateResponse, error) {
	v, err := c.rpc.ValidateTemplate(ctx, &executionv1.ValidateTemplateRequest{Template: &executionv1.TemplateSelector{Id: id, Revision: revision}})
	return v, decodeError(ctx, err)
}

// Attach obtains current allocation state for an exact environment reference.
func (c *Client) Attach(ctx context.Context, req executionenv.AttachEnvironmentRequest) (executionenv.AttachEnvironmentResponse, error) {
	v, err := c.rpc.AttachEnvironment(ctx, &executionv1.AttachEnvironmentRequest{Context: contextToProto(req.Context), Purpose: req.Purpose})
	if err != nil {
		return executionenv.AttachEnvironmentResponse{}, decodeError(ctx, err)
	}
	return attachFromProto(v)
}

// AcquireRun acquires one environment-wide run claim.
func (c *Client) AcquireRun(ctx context.Context, req executionenv.RunClaimRequest) (executionenv.RunClaim, error) {
	v, err := c.rpc.AcquireRun(ctx, &executionv1.AcquireRunRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), BindingId: req.BindingID, RunId: req.RunID, OperationId: req.OperationID, TtlMillis: req.TTL.Milliseconds()})
	if err != nil {
		return executionenv.RunClaim{}, decodeError(ctx, err)
	}
	return runClaimFromProto(v)
}
func (c *Client) RenewRun(ctx context.Context, req executionenv.RunClaimRequest) (executionenv.RunClaim, error) {
	v, err := c.rpc.RenewRun(ctx, &executionv1.RenewRunRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), BindingId: req.BindingID, RunId: req.RunID, ClaimId: req.ClaimID, Epoch: req.Epoch, GrantGeneration: req.GrantGeneration, OperationId: req.OperationID, TtlMillis: req.TTL.Milliseconds()})
	if err != nil {
		return executionenv.RunClaim{}, decodeError(ctx, err)
	}
	return runClaimFromProto(v)
}
func (c *Client) ReleaseRun(ctx context.Context, req executionenv.RunClaimRequest) error {
	_, err := c.rpc.ReleaseRun(ctx, &executionv1.ReleaseRunRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), BindingId: req.BindingID, RunId: req.RunID, ClaimId: req.ClaimID, Epoch: req.Epoch, GrantGeneration: req.GrantGeneration, OperationId: req.OperationID})
	return decodeError(ctx, err)
}
func (c *Client) referenceMutation(ctx context.Context, req executionenv.ReferenceRequest, call func(context.Context, *executionv1.ReferenceMutationRequest, ...grpc.CallOption) (*emptypb.Empty, error)) error {
	_, err := call(ctx, &executionv1.ReferenceMutationRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), BindingId: req.BindingID, OperationId: req.OperationID})
	return decodeError(ctx, err)
}
func (c *Client) CommitReference(ctx context.Context, req executionenv.ReferenceRequest) error {
	return c.referenceMutation(ctx, req, c.rpc.CommitReference)
}
func (c *Client) AbortReference(ctx context.Context, req executionenv.ReferenceRequest) error {
	return c.referenceMutation(ctx, req, c.rpc.AbortReference)
}
func (c *Client) PrepareReferenceDelete(ctx context.Context, req executionenv.ReferenceRequest) error {
	return c.referenceMutation(ctx, req, c.rpc.PrepareReferenceDelete)
}
func (c *Client) ConfirmReferenceDelete(ctx context.Context, req executionenv.ReferenceRequest) error {
	return c.referenceMutation(ctx, req, c.rpc.ConfirmReferenceDelete)
}
func (c *Client) CancelReferenceDelete(ctx context.Context, req executionenv.ReferenceRequest) error {
	return c.referenceMutation(ctx, req, c.rpc.CancelReferenceDelete)
}

// ReserveSuccessor reserves a successor reference and returns the admitted
// set it inherits from the source environment.
func (c *Client) ReserveSuccessor(
	ctx context.Context, req executionenv.ReferenceRequest,
) ([]string, error) {
	v, err := c.rpc.ReserveSuccessor(ctx, &executionv1.ReserveSuccessorRequest{
		Environment:          refToProto(req.Environment),
		Owner:                ownerToProto(req.Owner),
		SourceBindingId:      req.SourceBindingID,
		DestinationBindingId: req.BindingID,
		OperationId:          req.OperationID,
	})
	if err != nil {
		return nil, decodeError(ctx, err)
	}
	if !executionenv.ValidAdmittedCapabilities(v.GetAdmittedCapabilities()) {
		return nil, sanitizedProviderError()
	}
	return v.GetAdmittedCapabilities(), nil
}

func (c *Client) ListReferenceIntents(ctx context.Context, owner executionenv.Owner) ([]executionenv.ReferenceIntent, error) {
	return c.listReferenceIntents(ctx, &executionv1.ListReferenceIntentsRequest{Owner: ownerToProto(owner), Limit: 64})
}

func (c *Client) FindReferenceIntent(ctx context.Context, owner executionenv.Owner, environment executionenv.EnvironmentRef, binding string) (executionenv.ReferenceIntent, error) {
	intents, err := c.listReferenceIntents(ctx, &executionv1.ListReferenceIntentsRequest{Owner: ownerToProto(owner), Limit: 1, Environment: refToProto(environment), BindingId: binding})
	if err != nil {
		return executionenv.ReferenceIntent{}, err
	}
	if len(intents) != 1 {
		return executionenv.ReferenceIntent{}, &executionenv.Error{Code: executionenv.CodeNotFound, Message: "reference intent not found"}
	}
	return intents[0], nil
}

func (c *Client) ListAllReferenceIntents(ctx context.Context) ([]executionenv.ReferenceIntent, error) {
	return c.listReferenceIntents(ctx, &executionv1.ListReferenceIntentsRequest{Limit: 64})
}

func (c *Client) listReferenceIntents(ctx context.Context, req *executionv1.ListReferenceIntentsRequest) ([]executionenv.ReferenceIntent, error) {
	v, err := c.rpc.ListReferenceIntents(ctx, req)
	if err != nil {
		return nil, decodeError(ctx, err)
	}
	out := make([]executionenv.ReferenceIntent, 0, len(v.GetIntents()))
	for _, intent := range v.GetIntents() {
		created, timeErr := checkedTime(intent.GetCreatedAt())
		if timeErr != nil {
			return nil, sanitizedProviderError()
		}
		state := executionenv.ReferenceState(intent.GetState())
		if state != executionenv.ReferencePendingCreate && state != executionenv.ReferencePendingDelete {
			return nil, sanitizedProviderError()
		}
		owner := executionenv.Owner{}
		ownerOK := intent.GetOwner() == nil
		if intent.GetOwner() != nil {
			owner = executionenv.Owner{Issuer: intent.GetOwner().GetIssuer(), Subject: intent.GetOwner().GetSubject()}
			ownerOK = owner.Issuer != "" && owner.Subject != "" && len(owner.Issuer) <= executionenv.MaxIdentityBytes && len(owner.Subject) <= executionenv.MaxIdentityBytes
		}
		if !ownerOK {
			return nil, sanitizedProviderError()
		}
		out = append(out, executionenv.ReferenceIntent{Environment: refFromProto(intent.GetEnvironment()), Owner: owner, BindingID: intent.GetBindingId(), State: state, OperationID: intent.GetOperationId(), SourceBindingID: intent.GetSourceBindingId(), CreatedAt: created})
	}
	return out, nil
}

// ReleaseReference releases one durable binding reference.
func (c *Client) ReleaseReference(ctx context.Context, req executionenv.ReferenceReleaseRequest) error {
	_, err := c.rpc.ReleaseReference(ctx, &executionv1.ReleaseReferenceRequest{Context: contextToProto(req.Context)})
	return decodeError(ctx, err)
}

// ReplaceExecutor requests UID-checked administrative executor replacement.
func (c *Client) ReplaceExecutor(ctx context.Context, req executionenv.RetireEnvironmentRequest) error {
	_, err := c.rpc.ReplaceExecutor(ctx, &executionv1.ReplaceExecutorRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), ExpectedExecutionEpoch: req.ExpectedEpoch, ExpectedPodUid: req.ExpectedPodUID, ExpectedPvcUid: req.ExpectedPVCUID, OperationId: req.OperationID})
	return decodeError(ctx, err)
}

// RetireEnvironment requests administrative retirement.
func (c *Client) RetireEnvironment(ctx context.Context, req executionenv.RetireEnvironmentRequest) error {
	_, err := c.rpc.RetireEnvironment(ctx, &executionv1.RetireEnvironmentRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), ExpectedExecutionEpoch: req.ExpectedEpoch, ExpectedPodUid: req.ExpectedPodUID, ExpectedPvcUid: req.ExpectedPVCUID, OperationId: req.OperationID})
	return decodeError(ctx, err)
}

// DeleteRetiredEnvironment deletes retained storage after retirement proof.
func (c *Client) DeleteRetiredEnvironment(ctx context.Context, ref executionenv.EnvironmentRef, owner executionenv.Owner, expectedPVCUID, operationID string) error {
	_, err := c.rpc.DeleteRetiredEnvironment(ctx, &executionv1.DeleteRetiredEnvironmentRequest{Environment: refToProto(ref), Owner: ownerToProto(owner), ExpectedPvcUid: expectedPVCUID, OperationId: operationID})
	return decodeError(ctx, err)
}

// RevokeEnvironment atomically fences active runs and replays a matching operation receipt.
func (c *Client) RevokeEnvironment(ctx context.Context, ref executionenv.EnvironmentRef, owner executionenv.Owner, expectedGeneration uint64, operationID string) (uint64, error) {
	out, err := c.rpc.RevokeEnvironment(ctx, &executionv1.RevokeEnvironmentRequest{Environment: refToProto(ref), Owner: ownerToProto(owner), ExpectedGrantGeneration: expectedGeneration, OperationId: operationID})
	if err != nil {
		return 0, decodeError(ctx, err)
	}
	return out.GetGrantGeneration(), nil
}

// RecoverEnvironment clears a fence only after the provider verifies exact terminal evidence.
func (c *Client) RecoverEnvironment(ctx context.Context, req executionenv.RetireEnvironmentRequest) error {
	_, err := c.rpc.RecoverEnvironment(ctx, &executionv1.RecoverEnvironmentRequest{Environment: refToProto(req.Environment), Owner: ownerToProto(req.Owner), ExpectedExecutionEpoch: req.ExpectedEpoch, ExpectedPodUid: req.ExpectedPodUID, ExpectedPvcUid: req.ExpectedPVCUID, OperationId: req.OperationID})
	return decodeError(ctx, err)
}

func decodeError(ctx context.Context, err error) error {
	if err == nil {
		return nil
	}
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	st, ok := status.FromError(err)
	if !ok || len(st.Details()) != 1 {
		return sanitizedProviderError()
	}
	detail, ok := st.Details()[0].(*executionv1.ErrorDetail)
	if !ok {
		return sanitizedProviderError()
	}
	code := executionenv.ErrorCode(detail.Code)
	if !code.Valid() || st.Code() != grpcCodeForError(code) || (detail.Retryable && code != executionenv.CodeNotReady && code != executionenv.CodeUnauthenticated) {
		return sanitizedProviderError()
	}
	return &executionenv.Error{
		Code:      code,
		Message:   GenericProviderMessage,
		Retryable: detail.Retryable,
	}
}

// GenericProviderMessage replaces provider error text that is not passed through.
const GenericProviderMessage = "execution provider request failed"

func sanitizedProviderError() error {
	return &executionenv.Error{Code: executionenv.CodeInternal, Message: GenericProviderMessage}
}

func grpcCodeForError(code executionenv.ErrorCode) codes.Code {
	switch code {
	case executionenv.CodeInvalidArgument:
		return codes.InvalidArgument
	case executionenv.CodeUnauthenticated:
		return codes.Unauthenticated
	case executionenv.CodePermissionDenied:
		return codes.PermissionDenied
	case executionenv.CodeNotFound:
		return codes.NotFound
	case executionenv.CodeAlreadyExists:
		return codes.AlreadyExists
	case executionenv.CodeConflict, executionenv.CodeVersionMismatch, executionenv.CodeDirectoryNotEmpty:
		return codes.Aborted
	case executionenv.CodeNotReady:
		return codes.Unavailable
	case executionenv.CodeFenceUnknown:
		return codes.FailedPrecondition
	case executionenv.CodeResourceExhausted:
		return codes.ResourceExhausted
	default:
		return codes.Internal
	}
}
func ownerToProto(o executionenv.Owner) *executionv1.Owner {
	return &executionv1.Owner{Issuer: o.Issuer, Subject: o.Subject}
}
func refToProto(r executionenv.EnvironmentRef) *executionv1.EnvironmentRef {
	return &executionv1.EnvironmentRef{Id: r.ID, Revision: r.Revision}
}
func contextToProto(v executionenv.RequestContext) *executionv1.RequestContext {
	return &executionv1.RequestContext{Environment: refToProto(v.Environment), Owner: ownerToProto(v.Owner), BindingId: v.BindingID, RunId: v.RunID, ClaimId: v.ClaimID, Epoch: v.Epoch, GrantGeneration: v.GrantGeneration}
}
func refFromProto(r *executionv1.EnvironmentRef) executionenv.EnvironmentRef {
	return executionenv.EnvironmentRef{ID: r.GetId(), Revision: r.GetRevision()}
}
func runClaimFromProto(v *executionv1.RunClaimResponse) (executionenv.RunClaim, error) {
	expiry, err := checkedTime(v.GetExpiresAt())
	if err != nil || v.GetClaimId() == "" || v.GetRunId() == "" || v.GetEpoch() == 0 || v.GetGrantGeneration() == 0 {
		return executionenv.RunClaim{}, sanitizedProviderError()
	}
	return executionenv.RunClaim{Environment: refFromProto(v.GetEnvironment()), BindingID: v.GetBindingId(), RunID: v.GetRunId(), ClaimID: v.GetClaimId(), Epoch: v.GetEpoch(), GrantGeneration: v.GetGrantGeneration(), ExpiresAt: expiry}, nil
}

func ensureFromProto(v *executionv1.EnsureEnvironmentResponse) (executionenv.EnsureEnvironmentResponse, error) {
	if v == nil {
		return executionenv.EnsureEnvironmentResponse{}, sanitizedProviderError()
	}
	if !executionenv.ValidAdmittedCapabilities(v.GetAdmittedCapabilities()) {
		return executionenv.EnsureEnvironmentResponse{}, sanitizedProviderError()
	}
	return executionenv.EnsureEnvironmentResponse{
		Environment:          refFromProto(v.GetEnvironment()),
		Epoch:                v.GetEpoch(),
		Ready:                v.GetReady(),
		GrantGeneration:      v.GetGrantGeneration(),
		AdmittedCapabilities: v.GetAdmittedCapabilities(),
	}, nil
}
func attachFromProto(v *executionv1.AttachEnvironmentResponse) (executionenv.AttachEnvironmentResponse, error) {
	if v == nil {
		return executionenv.AttachEnvironmentResponse{}, sanitizedProviderError()
	}
	if !executionenv.ValidAdmittedCapabilities(v.GetAdmittedCapabilities()) {
		return executionenv.AttachEnvironmentResponse{}, sanitizedProviderError()
	}
	return executionenv.AttachEnvironmentResponse{
		Environment:          refFromProto(v.GetEnvironment()),
		Epoch:                v.GetEpoch(),
		Ready:                v.GetReady(),
		GrantGeneration:      v.GetGrantGeneration(),
		AdmittedCapabilities: v.GetAdmittedCapabilities(),
	}, nil
}
func checkedTime(v interface {
	CheckValid() error
	AsTime() time.Time
}) (time.Time, error) {
	if v == nil {
		return time.Time{}, errors.New("execution provider omitted timestamp")
	}
	if err := v.CheckValid(); err != nil {
		return time.Time{}, errors.New("execution provider returned invalid timestamp")
	}
	return v.AsTime(), nil
}

func executorContext(rc executionenv.RequestContext) *executorv1.RequestContext {
	return &executorv1.RequestContext{
		Environment: &executorv1.EnvironmentRef{
			Id:       rc.Environment.ID,
			Revision: rc.Environment.Revision,
		},
		Owner:           &executorv1.Owner{Issuer: rc.Owner.Issuer, Subject: rc.Owner.Subject},
		BindingId:       rc.BindingID,
		Epoch:           rc.Epoch,
		RunId:           rc.RunID,
		ClaimId:         rc.ClaimID,
		GrantGeneration: rc.GrantGeneration,
	}
}
