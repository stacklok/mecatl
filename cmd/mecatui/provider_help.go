package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
)

// writeProviderHelp describes the local provider-management surface without
// reading configuration, opening a credential store, or starting the embedded
// server. Help must be safe even when no provider has been configured yet.
func writeProviderHelp(out io.Writer, action string) error {
	var text string
	switch action {
	case "":
		text = `Usage: mecatui providers [status [PROVIDER] | setup [PROVIDER] | add PROVIDER [--no-login] | ` + providerLoginUsage + ` | logout PROVIDER | set-default PROVIDER [MODEL] | remove PROVIDER]

Manage providers and credentials used by the embedded server. These commands are host-local and do not change a remote mecated server.

Commands:
  status [PROVIDER]              show provider readiness
  setup [PROVIDER]               configure a provider interactively
  add PROVIDER [--no-login]      add a custom provider
  login PROVIDER [FLAGS]         save an API key, sign in with OIDC, or sign in with ChatGPT (chatgpt)
  logout PROVIDER                remove saved credentials
  set-default PROVIDER [MODEL]   set the embedded deployment default
  remove PROVIDER                remove a custom provider and its credentials

API keys, OIDC credentials, and ChatGPT subscription OAuth credentials are stored locally and are never printed. Environment credentials may take precedence. Manage ToolHive providers with ` + "`thv llm`" + `.

Start with ` + "`mecatui providers status`" + ` or ` + "`mecatui providers setup`" + `.
`
	case providerActionStatus:
		text = `Usage: mecatui providers status [PROVIDER]

Show provider readiness, authentication state, default model, and suggested next action. This command changes nothing and never prints credential values.
`
	case providerActionSetup:
		text = `Usage: mecatui providers setup [PROVIDER]

Configure a provider interactively. For a configured API-key provider, reuse the effective credential or replace it with separate save consent; an unknown name starts custom-provider setup. Successful setup offers a separate optional deployment-default action. Setup can write operator configuration and, when authentication is needed, locally managed credentials or OIDC enrollment.

Custom provider IDs contain 1–63 lowercase letters, digits, or hyphens; they must start with a letter and end with a letter or digit. Manage ToolHive providers with ` + "`thv llm`" + `.
`
	case providerActionAdd:
		text = `Usage: mecatui providers add PROVIDER [--no-login]

Add a custom provider to local settings, then collect its credentials. Use --no-login to save the provider without collecting credentials.

This command does not change a remote mecated server.
`
	case providerActionLogin:
		text = `Usage: mecatui providers ` + providerLoginUsage + `

Save an API key, sign in with OIDC, or sign in with a ChatGPT subscription (ChatGPT subscription OAuth, PROVIDER chatgpt). Use --no-browser to print the sign-in URL instead of opening it (OIDC, ToolHive, and chatgpt).

ChatGPT-only flags:
  --callback-port PORT                  fixed loopback callback port (0 picks one; otherwise 1024-65535), for SSH port forwarding with --no-browser
  --credential-store auto|keyring|file  token custody; file is an owner-only plaintext file readable by same-UID processes

Credentials are stored on this host for the embedded server and never printed. This command does not change a remote mecated server. Manage ToolHive credentials with ` + "`thv llm`" + `.
`
	case providerActionLogout:
		text = `Usage: mecatui providers logout PROVIDER

Remove locally stored credentials for PROVIDER. The provider configuration and default selection are unchanged. Environment credentials are not removed. For chatgpt, local tokens are cleared, remote revocation is attempted, and the registration is kept for re-login.

This is host-local for the embedded server and does not change a remote mecated server.
`
	case providerActionSetDefault:
		text = `Usage: mecatui providers set-default PROVIDER [MODEL]

Set the operator deployment default used by the embedded server that bare mecatui starts. PROVIDER must be ready to use under the current local provider configuration; when MODEL is omitted, the current selector is preserved for the same provider, otherwise its declared default is resolved. Providers without a default require an explicit selector. This writes local operator settings and does not change a remote mecated.

When no provider is usable, first run ` + "`mecatui providers setup`" + ` or ` + "`mecatui providers add PROVIDER`" + `, authenticate it if required, and confirm with ` + "`mecatui providers status`" + `.
`
	case providerActionRemove:
		text = `Usage: mecatui providers remove PROVIDER

Remove a custom provider and its locally stored credentials after confirmation. Built-in and ToolHive providers cannot be removed. This command does not change a remote mecated server.
`
	}
	_, err := fmt.Fprint(out, text)
	return err
}

func providerHelpResult(out io.Writer, action string) error {
	return errors.Join(flag.ErrHelp, writeProviderHelp(out, action))
}
