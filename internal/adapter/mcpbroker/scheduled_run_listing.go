package mcpbroker

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/stacklok/mecatl/engine/port"
	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/internal/identitybroker"
	contract "github.com/stacklok/mecatl/internal/mcpbroker"
)

var _ contract.ScheduledRunAttachment = (*Attachment)(nil)

// InstallScheduledRunCatalogue lists a scheduled run's gateway servers at
// its start and installs its catalogue (design "Tool discovery" in
// mcp-authorization.md, and "Scheduled-run session open"). A scheduled run
// has no workspace enrollment: its main agent lists each of l.Servers
// itself, in l.Run, and the catalogue keeps only the tools l.Tools records,
// so a tool a server adds after setup is neither offered nor callable. It
// never holds a sign-in tool, and the static declarations of gateway routes
// are dropped: with a nil l.Tools the run has no gateway tools at all.
//
// A server that lists no tools or only its sign-in tool, or whose listing
// AS-2 refuses with subject_unknown or consent_required, has lapsed since
// setup: the error wraps contract.ErrScheduledRunLapsed and nothing is
// installed. Any other failure, such as another refusal or the gateway not
// answering, is returned as it is, also installing nothing.
//
// Once installed, a gateway call through the attachment that finds such a
// lapse is answered without the connect link, and l.OnLapse is told.
func (a *Attachment) InstallScheduledRunCatalogue(ctx context.Context, l contract.ScheduledRunListing) (contract.ScheduledRunCatalogue, error) {
	if l.OnLapse == nil {
		return contract.ScheduledRunCatalogue{}, errors.New("mcpbroker: a scheduled run's catalogue needs its lapse report")
	}
	r := a.runtime
	if r.publication == nil {
		return contract.ScheduledRunCatalogue{}, ErrAuthenticatedDiscovery
	}
	// The listing is the attachment's operation, so closing the attachment
	// or deleting its session waits for it and ends it.
	operationCtx, done, err := a.beginOperation(ctx)
	if err != nil {
		return contract.ScheduledRunCatalogue{}, err
	}
	defer done()
	var kept []route
	seen := map[string]struct{}{}
	for _, rt := range r.catalogue.routes {
		if !r.viaGateway(rt) {
			kept = append(kept, rt)
			seen[rt.spec.Name] = struct{}{}
		}
	}
	if r.enrollment != nil {
		for _, name := range r.enrollment.occupied {
			seen[name] = struct{}{}
		}
	}
	var missing []string
	unrecorded := 0
	if l.Tools != nil && len(l.Servers) > 0 {
		staged, lacked, left, err := a.listScheduledRun(operationCtx, l, seen)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return contract.ScheduledRunCatalogue{}, ctxErr
			}
			return contract.ScheduledRunCatalogue{}, err
		}
		sortRoutes(staged)
		kept = append(kept, staged...)
		missing, unrecorded = lacked, left
	}
	listed, err := contract.NewScheduledRunCatalogue(attachmentTools(a, kept), missing)
	if err != nil {
		return contract.ScheduledRunCatalogue{}, fmt.Errorf("%w: materialize the scheduled run's catalogue", ErrInvalidCatalogue)
	}
	candidate := newAttachmentCatalogue(kept, listed.Tools(), nil)
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return contract.ScheduledRunCatalogue{}, contract.ErrAttachmentClosed
	}
	if err := a.stateErrorLocked(); err != nil {
		return contract.ScheduledRunCatalogue{}, err
	}
	if err := r.publication.WhileOpen(func() error {
		r.mu.RLock()
		defer r.mu.RUnlock()
		a.logical.mu.RLock()
		defer a.logical.mu.RUnlock()
		if r.closed || r.sessions[a.logical.ref.id] != a.logical || a.logical.deleted {
			return contract.ErrStateUnavailable
		}
		a.catalogue = candidate
		a.scheduledLapse = l.OnLapse
		return nil
	}); err != nil {
		return contract.ScheduledRunCatalogue{}, err
	}
	r.diag.Log(ctx, port.LevelInfo, "mcp broker scheduled run catalogue", diagnosticKeyEvent, diagnosticEventScheduledRunCatalogue,
		"reason", diagnosticReasonScheduledRunInstalled,
		"session", string(l.Root), "servers", len(l.Servers), "routes", len(kept), "missing", len(missing), "unrecorded", unrecorded)
	return listed, nil
}

// The scheduled_run_catalogue diagnostic event, with its reasons: a
// scheduled run's catalogue installed, or a lapse its listing or a gateway
// call found.
const (
	diagnosticEventScheduledRunCatalogue  = "scheduled_run_catalogue"
	diagnosticReasonScheduledRunInstalled = "installed"
	diagnosticReasonScheduledRunLapsed    = "lapsed"
)

// listScheduledRun lists each of l.Servers and returns the routes of the
// tools l.Tools records that it listed, the recorded tools it did not, and
// how many tools it listed that l.Tools does not record.
func (a *Attachment) listScheduledRun(ctx context.Context, l contract.ScheduledRunListing, seen map[string]struct{}) ([]route, []string, int, error) {
	r := a.runtime
	if l.Run.IsZero() {
		return nil, nil, 0, errors.New("mcpbroker: a scheduled run's listing needs its run")
	}
	if r.gateway == nil {
		return nil, nil, 0, errors.New("mcpbroker: a scheduled run's listing needs a gateway")
	}
	listing := &gatewayListing{r: r, root: string(l.Root), run: l.Run}
	var staged []route
	var missing []string
	unrecorded := 0
	for _, server := range l.Servers {
		if !r.gatewayRoutes(server) {
			return nil, nil, 0, fmt.Errorf("mcpbroker: the gateway does not route server %q", server)
		}
		tools, token, err := listing.list(ctx, server)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, nil, 0, ctxErr
			}
			if lapsedRefusal(err) {
				return nil, nil, 0, a.scheduledLapsed(ctx, l.Root, server, fmt.Errorf("%w: the gateway's authorization server refused to list server %q for the schedule's owner: %w", contract.ErrScheduledRunLapsed, server, err))
			}
			return nil, nil, 0, err
		}
		var offered, kept []GatewayTool
		listedNames := map[string]bool{}
		for _, t := range tools {
			if t.SignIn {
				continue
			}
			offered = append(offered, t)
			listedNames[t.Name] = true
			if l.Tools.Allows(server, t.Name) {
				kept = append(kept, t)
			}
		}
		unrecorded += len(offered) - len(kept)
		if len(offered) == 0 {
			return nil, nil, 0, a.scheduledLapsed(ctx, l.Root, server, fmt.Errorf("%w: server %q listed no tools for the schedule's owner, as when their account for it is no longer connected", contract.ErrScheduledRunLapsed, server))
		}
		for _, s := range l.Tools.Servers() {
			if s.Server != server {
				continue
			}
			for _, name := range s.Tools {
				if !listedNames[name] {
					missing = append(missing, server+"."+name)
				}
			}
		}
		if len(kept) == 0 {
			continue
		}
		capabilities, err := gatewayCapabilities(server, kept, token)
		if err != nil {
			return nil, nil, 0, err
		}
		for _, definition := range capabilities.Tools {
			rt, err := validateAuthenticatedRoute(server, definition, seen)
			if err != nil {
				return nil, nil, 0, err
			}
			rt.broker = true
			seen[rt.spec.Name] = struct{}{}
			staged = append(staged, rt)
		}
	}
	slices.Sort(missing)
	return staged, slices.Compact(missing), unrecorded, nil
}

// lapsedRefusal reports a refusal of a gateway listing that a schedule's
// owner can fix by connecting their account: AS-2 does not know them
// (subject_unknown) or wants their approval for Mecatl (consent_required).
// Setup leaves such a server out, and a scheduled run's listing ends the run
// on it, so the two agree on what the owner can fix.
func lapsedRefusal(err error) bool {
	return errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonSubjectUnknown, "")) ||
		errors.Is(err, identitybroker.ReasonError(identitybroker.ReasonConsentRequired, ""))
}

// scheduledLapsed logs a lapse a scheduled run's listing found on server
// and returns err.
func (a *Attachment) scheduledLapsed(ctx context.Context, root session.SessionID, server string, err error) error {
	a.runtime.diag.Log(ctx, port.LevelWarn, "mcp broker scheduled run lapsed", diagnosticKeyEvent, diagnosticEventScheduledRunCatalogue,
		"reason", diagnosticReasonScheduledRunLapsed, "session", string(root), "server", server)
	return err
}

// scheduledRunLapse returns the lapse report of a scheduled run's
// attachment, nil for any other.
func (a *Attachment) scheduledRunLapse() func(context.Context, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.scheduledLapse
}

// outcomeScheduledRunLapsed is a scheduled run's gateway call that found a
// lapse its schedule's owner must fix. Unlike the interactive outcomes it
// carries no connect link: nobody is present to open it, and the run ends.
func outcomeScheduledRunLapsed(server, code string) gatewayOutcome {
	return gatewayOutcome{code: code, text: "MCP gateway call not run: the schedule's owner must reconnect their " + server +
		" account and set the schedule up again; this run ends (code " + code + ")."}
}

// scheduledLapseCode reports whether code, a gateway call's outcome, is a
// lapse in a scheduled run: the call was answered with connection_required,
// which also stands for an AS-2 refusal with subject_unknown, or refused
// with consent_required.
func scheduledLapseCode(code string) bool {
	return code == outcomeConnectionRequired("", "").code || code == outcomeConsentRequired.code
}
