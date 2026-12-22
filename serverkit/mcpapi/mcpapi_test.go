package mcpapi_test

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stacklok/mecatl/serverkit/mcpapi"
)

func TestErrUnknownServerMatchesWhenWrapped(t *testing.T) {
	err := fmt.Errorf("resources of %q: %w", "nope", mcpapi.ErrUnknownServer)
	if !errors.Is(err, mcpapi.ErrUnknownServer) {
		t.Fatalf("a wrapped ErrUnknownServer must match itself: %v", err)
	}
}
