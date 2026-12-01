package execution

import (
	"testing"

	"github.com/stacklok/mecatl/internal/adapter/kubernetes/client"
	executorclient "github.com/stacklok/mecatl/internal/executor/client"
)

func TestSentinelsAreTheInternalOnes(t *testing.T) {
	for got, want := range map[error]error{
		ErrExecutorServicesMissing: client.ErrExecutorServicesMissing,
		ErrOutcomeUnknown:          executorclient.ErrOutcomeUnknown,
		ErrStorageTimeout:          executorclient.ErrStorageTimeout,
		ErrLimitExceeded:           executorclient.ErrLimitExceeded,
	} {
		if got != want {
			t.Fatalf("%v is not the internal sentinel", got)
		}
	}
}
