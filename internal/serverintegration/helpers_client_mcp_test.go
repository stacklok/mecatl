package serverintegration

import (
	mecatlv1 "github.com/stacklok/mecatl/contracts/gen/go/mecatl/v1"
)

// The one header value used across these tests. It is deliberately a distinctive
// literal so a leak into a log, an event, or an error is unmistakable.
const secretHeaderValue = "Bearer zzz-scenario9-secret-token-zzz"

func protoMCPEntry() *mecatlv1.McpServerSpec {
	return &mecatlv1.McpServerSpec{
		Name:    "notes",
		Url:     "https://mcp.example/mcp",
		Type:    "http",
		Headers: map[string]string{"Authorization": secretHeaderValue},
	}
}
