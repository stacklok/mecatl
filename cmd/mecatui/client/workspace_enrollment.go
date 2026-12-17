package client

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"strings"

	"github.com/stacklok/mecatl/cmd/mecatui/internal/terminaltext"
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

// WorkspaceEnrollmentStatus is the safe whole-bundle client state.
type WorkspaceEnrollmentStatus string

const (
	// WorkspaceEnrollmentPending indicates that workspace services are connecting.
	WorkspaceEnrollmentPending WorkspaceEnrollmentStatus = "pending"
	// WorkspaceEnrollmentConnected indicates that all workspace services connected.
	WorkspaceEnrollmentConnected WorkspaceEnrollmentStatus = "connected"
	// WorkspaceEnrollmentCancelled indicates that the enrollment was cancelled.
	WorkspaceEnrollmentCancelled WorkspaceEnrollmentStatus = "cancelled"
	// WorkspaceEnrollmentDenied indicates that the user declined consent.
	WorkspaceEnrollmentDenied WorkspaceEnrollmentStatus = "denied"
	// WorkspaceEnrollmentExpired indicates that the enrollment's TTL elapsed
	// before it completed.
	WorkspaceEnrollmentExpired WorkspaceEnrollmentStatus = "expired"
	// WorkspaceEnrollmentFailed indicates that the enrollment failed.
	WorkspaceEnrollmentFailed WorkspaceEnrollmentStatus = "failed"
)

// WorkspaceEnrollment contains only whole-bundle progress. PresentationURL is
// ephemeral command output: the UI opens it and never stores or renders it.
type WorkspaceEnrollment struct {
	ID               string
	Status           WorkspaceEnrollmentStatus
	RequiredServices uint32
	PresentationURL  string
}

// WorkspaceEnrollmentController is deliberately separate from permission and
// per-tool MCP authorization controls. No method accepts a backend selector.
type WorkspaceEnrollmentController interface {
	ConnectWorkspaceServices(context.Context, string) (WorkspaceEnrollment, error)
	RetryWorkspaceEnrollment(context.Context, string, string) (WorkspaceEnrollment, error)
	CancelWorkspaceEnrollment(context.Context, string, string) (WorkspaceEnrollment, error)
}

// ConnectWorkspaceServices starts whole-bundle workspace service enrollment.
func (c *Client) ConnectWorkspaceServices(ctx context.Context, sessionID string) (WorkspaceEnrollment, error) {
	response, err := c.svc.ConnectWorkspaceServices(ctx, &mecatlv1.WorkspaceEnrollmentConnectRequest{SessionId: sessionID})
	if err != nil {
		return WorkspaceEnrollment{}, fmt.Errorf("connect workspace services: %w", err)
	}
	return workspaceEnrollmentFrom(response), nil
}

// RetryWorkspaceEnrollment retries an incomplete workspace service enrollment.
func (c *Client) RetryWorkspaceEnrollment(ctx context.Context, sessionID, enrollmentID string) (WorkspaceEnrollment, error) {
	response, err := c.svc.RetryWorkspaceEnrollment(ctx, &mecatlv1.WorkspaceEnrollmentControlRequest{SessionId: sessionID, EnrollmentId: enrollmentID})
	if err != nil {
		return WorkspaceEnrollment{}, fmt.Errorf("retry workspace enrollment: %w", err)
	}
	return workspaceEnrollmentFrom(response), nil
}

// CancelWorkspaceEnrollment cancels an incomplete workspace service enrollment.
func (c *Client) CancelWorkspaceEnrollment(ctx context.Context, sessionID, enrollmentID string) (WorkspaceEnrollment, error) {
	response, err := c.svc.CancelWorkspaceEnrollment(ctx, &mecatlv1.WorkspaceEnrollmentControlRequest{SessionId: sessionID, EnrollmentId: enrollmentID})
	if err != nil {
		return WorkspaceEnrollment{}, fmt.Errorf("cancel workspace enrollment: %w", err)
	}
	return workspaceEnrollmentFrom(response), nil
}

func workspaceEnrollmentFrom(response *mecatlv1.WorkspaceEnrollment) WorkspaceEnrollment {
	if response == nil {
		return WorkspaceEnrollment{}
	}
	return WorkspaceEnrollment{
		ID: response.GetEnrollmentId(), Status: WorkspaceEnrollmentStatus(response.GetStatus()),
		RequiredServices: response.GetRequiredServices(), PresentationURL: response.GetPresentationUrl(),
	}
}

// ValidateBrowserURL reports whether raw is safe to hand to the system browser
// launcher or to show as a link. It must be https, or plain http only for a
// loopback host, and it must name a host. A leading '-' is refused so the
// launcher can never read the URL as an option. Every caller that opens or
// displays a server-supplied URL goes through it.
func ValidateBrowserURL(raw string) error {
	if raw == "" || strings.HasPrefix(raw, "-") || strings.ContainsFunc(raw, func(r rune) bool { return r <= ' ' || r == 0x7f || r == '\u2028' || r == '\u2029' }) ||
		terminaltext.Sanitize(raw) != raw {
		// A link the footer would render differently (C1 controls, format
		// characters, invalid UTF-8) must not be copied as something else.
		return errInvalidBrowserURL
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() == "" {
		return errInvalidBrowserURL
	}
	switch parsed.Scheme {
	case "https":
		return nil
	case "http":
		if isLoopbackHost(parsed.Hostname()) {
			return nil
		}
	}
	return errInvalidBrowserURL
}

var errInvalidBrowserURL = errors.New("server returned an invalid link: it must be https (or http on loopback) and name a host")

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
