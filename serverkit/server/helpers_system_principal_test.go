package server_test

import (
	"context"

	"github.com/stacklok/mecatl/engine/session"
	"github.com/stacklok/mecatl/serverkit/sysprincipal"
)

// systemContext returns ctx carrying the explicit system principal for the
// internal root named subject, the principal the root module's
// internal/syscaller.Context stamps (that package is out of this module's
// reach). Subjects are the syscaller.Root values, such as "scheduler" or
// sysprincipal.StaleSessionReconcileSubject.
func systemContext(ctx context.Context, subject string) context.Context {
	return session.WithPrincipal(ctx, &session.Principal{
		Issuer:    sysprincipal.Issuer,
		Subject:   subject,
		GrantType: session.GrantTypeSystem,
	})
}
