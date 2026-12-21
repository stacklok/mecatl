package mcpbroker

import (
	"context"
	"slices"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/engine/tool"
	identitybroker "github.com/stacklok/mecatl/identitybroker/contract"
	"github.com/stacklok/mecatl/serverkit/agentcredential"
)

// ScheduledRunAttachment is the part of an attachment that installs a
// scheduled run's catalogue. A scheduled run has no workspace enrollment:
// at its start its main agent lists the gateway servers its schedule was set
// up with, and its catalogue keeps only the tools setup recorded (design
// "Tool discovery" in mcp-authorization.md, and "Scheduled-run session
// open").
type ScheduledRunAttachment interface {
	// InstallScheduledRunCatalogue lists l.Servers and installs the run's
	// catalogue, in place of the attachment's static declarations of gateway
	// routes. A lapse its schedule's owner can fix is a *ScheduledRunLapse
	// naming the server, which wraps ErrScheduledRunLapsed; any other failure is returned as it is. Either
	// way nothing is installed.
	InstallScheduledRunCatalogue(context.Context, ScheduledRunListing) (ScheduledRunCatalogue, error)
}

// ScheduledRunListing is what a scheduled run's catalogue is listed from.
type ScheduledRunListing struct {
	// Root is the run's root session, whose main agent lists.
	Root session.SessionID
	// Run is the run the listings are authorized in.
	Run agentcredential.Run
	// Tools is the schedule's tool list, the tools setup recorded; nil for a
	// run that lists nothing: one opened without a grant, or one running a
	// named definition. Its catalogue then has no gateway tools.
	Tools *identitybroker.ToolList
	// Servers are the gateway servers in the run's root's ceiling that the
	// tool list names: the servers listed.
	Servers []string
	// OnLapse is told of a lapse a gateway call finds during the run, with a
	// *ScheduledRunLapse naming the server, which wraps
	// ErrScheduledRunLapsed. It is called before the call
	// returns, so it can end the run before the model sees the result.
	OnLapse func(context.Context, error)
}

// ScheduledRunCatalogue is the catalogue a scheduled run's listing
// installed, and what the listing lacked. It is one snapshot: a run's engine
// and its carried authority are built from Tools and ToolNames, never by
// reading the attachment again. Unlike a WorkspaceCatalogue's, its tools are
// the attachment's own, not wrappers, so a gateway tool still offers its
// helper variant to the run's subagents and team members.
type ScheduledRunCatalogue struct {
	tools        []tool.Tool
	toolNames    []string
	missingTools []string
}

// NewScheduledRunCatalogue checks tools as NewWorkspaceCatalogue does,
// failing with ErrInvalidScheduledRunCatalogue, takes their names from one
// read of each specification, and records missingTools, the tools setup
// recorded that the listing lacked, each as "<server>.<tool>", sorted.
func NewScheduledRunCatalogue(tools []tool.Tool, missingTools []string) (ScheduledRunCatalogue, error) {
	_, names, err := catalogueSpecs(tools, ErrInvalidScheduledRunCatalogue)
	if err != nil {
		return ScheduledRunCatalogue{}, err
	}
	return ScheduledRunCatalogue{tools: slices.Clone(tools), toolNames: names, missingTools: slices.Clone(missingTools)}, nil
}

// Tools returns a copied slice of the catalogue's executable tools.
func (c ScheduledRunCatalogue) Tools() []tool.Tool { return slices.Clone(c.tools) }

// ToolNames returns the copied exact tool-name set of Tools.
func (c ScheduledRunCatalogue) ToolNames() []string { return slices.Clone(c.toolNames) }

// MissingTools names the tools setup recorded that the run's listing lacked,
// such as one renamed upstream, each as "<server>.<tool>", sorted. The run
// goes on without them.
func (c ScheduledRunCatalogue) MissingTools() []string { return slices.Clone(c.missingTools) }
