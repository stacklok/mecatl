package mcp

import (
	"context"
	"errors"
	"fmt"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/stacklok/mecatl/internal/adapter/toolkit"
	"github.com/stacklok/mecatl/serverkit/mcpapi"
)

// Resource is defined in the leaf package serverkit/mcpapi so the session server can
// name it without importing this adapter. The alias names the identical type.
type Resource = mcpapi.Resource

// ResourceContents is defined in the leaf package serverkit/mcpapi; the alias names
// the identical type.
type ResourceContents = mcpapi.ResourceContents

// resourceFromSDK translates an SDK *Resource into the adapter value object,
// tagging it with the owning server name. A nil input yields the zero value.
func resourceFromSDK(server string, r *mcpsdk.Resource) Resource {
	if r == nil {
		return Resource{Server: server, ReadOnly: true}
	}
	return Resource{
		Server:      server,
		URI:         r.URI,
		Name:        r.Name,
		Title:       r.Title,
		Description: r.Description,
		MIMEType:    r.MIMEType,
		Size:        r.Size,
		ReadOnly:    true,
	}
}

// resourceContentsFromSDK translates an SDK *ResourceContents chunk into the
// adapter value object. A nil input yields the zero value.
func resourceContentsFromSDK(c *mcpsdk.ResourceContents) ResourceContents {
	if c == nil {
		return ResourceContents{}
	}
	return ResourceContents{
		URI:      c.URI,
		MIMEType: c.MIMEType,
		Text:     c.Text,
		Blob:     c.Blob,
	}
}

// flattenResourceContents renders the chunks of a read resource into a single
// model-facing string. Text chunks are included verbatim; binary (Blob) chunks
// are summarized as "[binary resource: <mime>, <n> bytes]" — never base64-dumped
// — mirroring tool.go's non-text content summarization. The whole result is
// truncated to toolkit.MaxOutputBytes so a large resource cannot blow the
// context budget.
func flattenResourceContents(chunks []ResourceContents) string {
	var out string
	for i, c := range chunks {
		if i > 0 {
			out += "\n"
		}
		switch {
		case len(c.Blob) > 0:
			mime := c.MIMEType
			if mime == "" {
				mime = "application/octet-stream"
			}
			out += fmt.Sprintf("[binary resource: %s, %d bytes]", mime, len(c.Blob))
		default:
			out += c.Text
		}
	}
	return toolkit.Truncate(out, toolkit.MaxOutputBytes)
}

// listResources pages through the server's resources and returns them as adapter
// value objects. It is a thin wrapper over the SDK list call; a nil session is a
// programming error (Connect always sets one).
func (s *Server) listResources(ctx context.Context) ([]Resource, error) {
	var out []Resource
	for r, err := range s.session.Resources(ctx, nil) {
		if err != nil {
			return nil, err
		}
		out = append(out, resourceFromSDK(s.name, r))
	}
	return out, nil
}

func (s *Server) listResourcesBounded(ctx context.Context, sess *mcpsdk.ClientSession, budget *CandidateListBudget) ([]Resource, error) {
	var out []Resource
	cursor := ""
	seen := make(map[string]struct{})
	for {
		page, err := sess.ListResources(ctx, &mcpsdk.ListResourcesParams{Cursor: cursor})
		if err != nil {
			return nil, err
		}
		if page == nil {
			return nil, errors.New("mcp: nil resources list page")
		}
		if err := budget.consumePage(len(page.Resources)); err != nil {
			return nil, err
		}
		for _, resource := range page.Resources {
			out = append(out, resourceFromSDK(s.name, resource))
		}
		if page.NextCursor == "" {
			return out, nil
		}
		if _, duplicate := seen[page.NextCursor]; duplicate {
			return nil, errors.New("mcp: resources list cursor cycle")
		}
		seen[page.NextCursor] = struct{}{}
		cursor = page.NextCursor
	}
}

// readResource fetches a single resource by URI and returns its (translated)
// content chunks. The caller decides how to render them (flattenResourceContents
// for the model-facing tool). The ReadResource call rides through withSession so
// a dropped session is re-established transparently (one bounded reconnect).
func (s *Server) readResource(ctx context.Context, uri string) ([]ResourceContents, error) {
	var res *mcpsdk.ReadResourceResult
	err := s.withSession(ctx, func(sess *mcpsdk.ClientSession) error {
		var err error
		res, err = sess.ReadResource(ctx, &mcpsdk.ReadResourceParams{URI: uri})
		return err
	})
	if err != nil {
		return nil, err
	}
	out := make([]ResourceContents, 0, len(res.Contents))
	for _, c := range res.Contents {
		out = append(out, resourceContentsFromSDK(c))
	}
	return out, nil
}
