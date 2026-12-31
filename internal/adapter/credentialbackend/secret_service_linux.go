//go:build linux

package credentialbackend

import (
	"context"
	"os"
)

// MaybeRunHelper must be the first statement of main (and of TestMain in
// packages that exercise Linux auto selection). It registers the private
// same-executable Secret Service probe and, when args is exactly that probe
// invocation, runs it and exits. Without it, Linux auto selection fails closed.
func MaybeRunHelper(args []string) {
	helperRegistered.Store(true)
	if len(args) == 2 && args[1] == secretServiceHelperArg {
		os.Exit(secretServiceHelper(context.Background()))
	}
}
