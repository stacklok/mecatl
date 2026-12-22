package apicheck

import (
	"testing"

	"github.com/stacklok/toolhive-core/audit"
	"github.com/stacklok/toolhive/pkg/oauthproto"

	"github.com/stacklok/mecatl/serverkit/resourceurl"
	"github.com/stacklok/mecatl/serverkit/server"
)

// TestServerkitModuleToolHiveConstantsMatch guards the constants the serverkit module
// keeps locally so it does not require ToolHive: each must equal, byte for byte,
// the ToolHive constant it stands for. The root module requires ToolHive, so the
// comparison lives here.
func TestServerkitModuleToolHiveConstantsMatch(t *testing.T) {
	for _, c := range []struct {
		name, local, toolhive string
	}{
		{"resourceurl.WellKnownOAuthResourcePath", resourceurl.WellKnownOAuthResourcePath, oauthproto.WellKnownOAuthResourcePath},
		{"server.AuditOutcomeSuccess", server.AuditOutcomeSuccess, audit.OutcomeSuccess},
		{"server.AuditOutcomeDenied", server.AuditOutcomeDenied, audit.OutcomeDenied},
		{"server.AuditOutcomeError", server.AuditOutcomeError, audit.OutcomeError},
	} {
		if c.local != c.toolhive {
			t.Errorf("%s = %q, want ToolHive's %q", c.name, c.local, c.toolhive)
		}
	}
}
