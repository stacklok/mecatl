package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"

	"github.com/stacklok/mecatl/internal/adapter/clientauth"
	"github.com/stacklok/mecatl/internal/flaghelp"
)

func runRemoteLogout(sel profileSelection, address string, args []string) error {
	fs := flag.NewFlagSet("mecatui logout", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var trailing profileSelection
	registerProfileFlags(fs, &trailing)
	fs.Usage = func() {
		fmt.Fprintln(os.Stderr, "Usage: mecatui logout ADDRESS")
		fmt.Fprintln(os.Stderr, "Remove the saved target and credential. Provider revocation is bounded best effort; local removal still proceeds if the issuer is unavailable.")
		flaghelp.PrintDefaults(fs.Output(), fs)
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("logout: unexpected arguments after ADDRESS; usage: mecatui logout ADDRESS")
	}
	paths, err := resolveMergedProfilePaths(sel, trailing)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	// Existing-only opens: logout never creates a missing profile directory.
	root := paths.ClientAuthDir()
	registry, err := clientauth.OpenExistingRegistry(root)
	if err != nil {
		return fmt.Errorf("logout: opening the connection registry failed: %w", err)
	}

	var creds *clientauth.Credentials
	store, _, storeErr := clientauth.OpenExistingCredentialStore(ctx, root)
	if storeErr == nil {
		defer func() { _ = store.Close() }()
		creds, _ = clientauth.NewCredentials(store)
	}
	result, err := clientauth.Logout(ctx, address, clientauth.LogoutConfig{
		Registry: registry, Credentials: creds,
		// Each revocation uses its retained connection's own address policy and roots.
		HTTPClientForConnection: logoutIssuerClient,
	})
	if err != nil {
		if errors.Is(err, clientauth.ErrIncompleteLogout) {
			writeLogoutResult(os.Stderr, result)
			return fmt.Errorf("logout: local cleanup incomplete: %w", err)
		}
		return fmt.Errorf("logout: %w", err)
	}
	writeLogoutResult(os.Stderr, result)
	return nil
}

func logoutIssuerClient(ctx context.Context, conn clientauth.Connection) (*http.Client, bool, error) {
	var ca []byte
	if conn.IssuerCAFile != "" {
		read, err := os.ReadFile(conn.IssuerCAFile)
		if err != nil {
			return nil, false, err
		}
		ca = read
	}
	client, err := clientauth.IssuerHTTPClient(ctx, conn.IssuerAddressPolicy, conn.Identity.Issuer, ca)
	return client, true, err
}

func writeLogoutResult(out io.Writer, result clientauth.LogoutResult) {
	if result.Entries == 0 {
		_, _ = fmt.Fprintf(out, "no saved login for %s\n", result.Target)
		return
	}
	if result.RegistryDeleted {
		credentialWord := "credential"
		if result.CredentialsDeleted != 1 {
			credentialWord = "credentials"
		}
		suffix := ""
		if result.CredentialsMissing > 0 {
			suffix = fmt.Sprintf(", %d already absent", result.CredentialsMissing)
		}
		_, _ = fmt.Fprintf(out, "removed saved login for %s (%d %s removed%s)\n", result.Target, result.CredentialsDeleted, credentialWord, suffix)
	} else {
		_, _ = fmt.Fprintf(out, "logout for %s is incomplete; saved metadata was retained to keep unresolved credentials reachable\n", result.Target)
	}
	if result.RevocationsFailed > 0 {
		_, _ = fmt.Fprintln(out, "provider revocation was unavailable or incomplete; local cleanup was attempted independently")
		if result.RevocationError != "" {
			_, _ = fmt.Fprintf(out, "revocation cause: %s\n", result.RevocationError)
		}
	}
	for _, issue := range result.Issues {
		if issue.Identity.ClientID != "" {
			_, _ = fmt.Fprintf(out, "retained identity issuer=%q client-id=%q: %s\n", issue.Identity.Issuer, issue.Identity.ClientID, issue.Stage)
		} else {
			_, _ = fmt.Fprintf(out, "logout state: %s\n", issue.Stage)
		}
	}
}
