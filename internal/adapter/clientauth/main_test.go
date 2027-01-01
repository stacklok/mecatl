package clientauth

import (
	"os"
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/credentialbackend"
)

func TestMain(m *testing.M) {
	credentialbackend.MaybeRunHelper(os.Args)
	os.Exit(m.Run())
}
