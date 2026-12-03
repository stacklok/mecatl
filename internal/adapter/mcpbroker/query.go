package mcpbroker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	mcpadapter "github.com/stacklok/mecatl/internal/adapter/mcp"
	"github.com/stacklok/mecatl/internal/adapter/mcp/jq"
)

type callMcpWithQueryArgs struct {
	Server   string          `json:"server"`
	Tool     string          `json:"tool"`
	Args     json.RawMessage `json:"args"`
	JQFilter string          `json:"jq_filter"`
}

// attachmentQueryTool performs both the native broker call and the jq projection
// while its attachment operation remains live. The unfiltered response therefore
// never leaves the attachment as a model-facing ToolResult.
type attachmentQueryTool struct{ attachment *Attachment }

var _ tool.AuthorizationRequester = (*attachmentQueryTool)(nil)

func (*attachmentQueryTool) Spec() tool.ToolSpec { return mcpadapter.CallMcpWithQuerySpec() }
func (*attachmentQueryTool) ReadOnly() bool      { return true }

func (*attachmentQueryTool) target(call session.ToolCall) (session.ToolCall, string, error) {
	var args callMcpWithQueryArgs
	if msg, ok := session.ParseArgs(call, &args); !ok {
		return session.ToolCall{}, "", errors.New(msg)
	}
	server, toolName, filter := strings.TrimSpace(args.Server), strings.TrimSpace(args.Tool), strings.TrimSpace(args.JQFilter)
	if server == "" || toolName == "" || filter == "" {
		return session.ToolCall{}, "", errors.New(`the "server", "tool", and "jq_filter" arguments are required`)
	}
	remoteArgs, msg := mcpadapter.NormalizeRemoteArgs(args.Args)
	if msg != "" {
		return session.ToolCall{}, "", errors.New(msg)
	}
	if err := jq.Validate(filter); err != nil {
		return session.ToolCall{}, "", err
	}
	name := "mcp__" + server + "__" + toolName
	if !strings.HasPrefix(name, "mcp__") || strings.Contains(server, "__") || strings.Contains(toolName, "__") {
		return session.ToolCall{}, "", errors.New(`the "tool" argument must be the bare remote tool name, without an "mcp__<server>__" prefix`)
	}
	return session.NewToolCall(call.ID, name, append(json.RawMessage(nil), remoteArgs...)), filter, nil
}

func (t *attachmentQueryTool) native(ctx context.Context, call session.ToolCall, filter string) (tool.Tool, error) {
	route, ok := t.attachment.lookupRoute(call.Name)
	if !ok {
		t.attachment.runtime.logRouteUnavailable(ctx, t.attachment.logical.ref.SessionID(), diagnosticRouteSurfaceQuery)
		return nil, errors.New("broker tool route is unavailable")
	}
	return routeTool(&sessionTool{attachment: t.attachment, route: route, queryFilter: filter}), nil
}

func (t *attachmentQueryTool) RequestAuthorization(ctx context.Context, call session.ToolCall) (session.ExternalAuthorization, bool, error) {
	if err := ctx.Err(); err != nil {
		return session.ExternalAuthorization{}, false, err
	}
	native, filter, err := t.target(call)
	if err != nil {
		// Argument and route validation are local and have not started OAuth.
		// Execute repeats the pure checks and returns a model-visible ToolResult.
		return session.ExternalAuthorization{}, false, nil
	}
	target, err := t.native(ctx, native, filter)
	if err != nil {
		// Route resolution is local too; preserve the normal tool-error path.
		return session.ExternalAuthorization{}, false, nil
	}
	requester, ok := target.(tool.AuthorizationRequester)
	if !ok {
		return session.ExternalAuthorization{}, false, nil
	}
	return requester.RequestAuthorization(ctx, native)
}

func (t *attachmentQueryTool) AbortAuthorization(ctx context.Context, authorization session.ExternalAuthorization) error {
	_, err := t.attachment.CancelAuthorization(ctx, authorization)
	return err
}

func queryFailureReason(err error) string {
	message := err.Error()
	switch {
	case strings.Contains(message, "query result could not be projected within limits"):
		return diagnosticQueryReasonProjectionLimit
	case strings.Contains(message, "query transport failed"), strings.Contains(message, "connect query target"):
		return diagnosticQueryReasonTransport
	case strings.Contains(message, "query target unavailable"):
		return diagnosticQueryReasonTargetUnavailable
	default:
		return diagnosticQueryReasonExecutionUncertain
	}
}

func (t *attachmentQueryTool) Execute(ctx context.Context, call session.ToolCall, env tool.Environment) (session.ToolResult, error) {
	if err := ctx.Err(); err != nil {
		return session.ToolResult{}, err
	}
	native, filter, err := t.target(call)
	if err != nil {
		return session.NewToolError(call.ID, fmt.Sprintf("CallMcpWithQuery: %v", err)), nil
	}
	target, err := t.native(ctx, native, filter)
	if err != nil {
		return session.NewToolError(call.ID, fmt.Sprintf("CallMcpWithQuery: %v", err)), nil
	}
	result, err := target.Execute(ctx, native, env)
	if err != nil {
		t.attachment.runtime.logQueryFailure(ctx, queryFailureReason(err))
		// The protected route claims before transport; never retry an uncertain call.
		return session.NewToolError(call.ID, "CallMcpWithQuery: target may have succeeded; automatic replay refused after a query transport or projection failure"), nil
	}
	result.CallID = call.ID
	return result, nil
}

// CallMcpWithQueryTool exposes the attachment-bound query wrapper to composition.
// Nil means the attachment has no currently eligible frozen routes.
func (a *Attachment) CallMcpWithQueryTool() tool.Tool {
	if a == nil || a.runtime.queryCaller == nil || len(a.Tools()) == 0 {
		return nil
	}
	query := &attachmentQueryTool{attachment: a}
	if a.runtime.queryNeedsNoAuthorization() {
		return gatewayQueryTool{query: query}
	}
	return query
}

// queryNeedsNoAuthorization reports that no route a query can reach requires
// the MCP broker's authorization: r has a gateway, and each protected route
// of its catalogue is sent through it. A route workspace enrollment adds is
// one too (checkGateway).
func (r *Runtime) queryNeedsNoAuthorization() bool {
	if r.gateway == nil {
		return false
	}
	for _, rt := range r.catalogue.routes {
		if rt.oauth != nil && (!rt.broker || !r.gatewayRoutes(rt.backend)) {
			return false
		}
	}
	return true
}

// gatewayQueryTool is the query tool of a runtime whose every protected route
// is sent through the identity broker's gateway. No call it makes needs the
// MCP broker's authorization, so it offers none, as a gateway route's own
// tool does (routeTool): a run that cannot present one, such as a scheduled
// run, still calls it.
type gatewayQueryTool struct{ query *attachmentQueryTool }

func (t gatewayQueryTool) Spec() tool.ToolSpec { return t.query.Spec() }
func (t gatewayQueryTool) ReadOnly() bool      { return t.query.ReadOnly() }

func (t gatewayQueryTool) Execute(ctx context.Context, call session.ToolCall, env tool.Environment) (session.ToolResult, error) {
	return t.query.Execute(ctx, call, env)
}
