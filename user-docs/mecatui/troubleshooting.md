---
sidebar_position: 12
title: Troubleshoot mecatui
description:
  Diagnose mecatui startup, connection, authentication, TLS, and session
  problems.
---

# Troubleshoot mecatui

Start by identifying whether you are running embedded `mecatui` or
`mecatui connect ADDRESS`. The first owns a local server; the second only
displays and controls the server it reaches.

Press `f9` (or your configured `ExpandConversation` binding) to show a
permanent error card's complete sanitized message.

## Embedded startup says no provider is available

Embedded mode detects provider credentials from its environment and a saved
`chatgpt` sign-in. Set one supported provider credential, run
`mecatui providers login chatgpt`, or use the explicit offline path while
learning the UI:

```sh
mecatui --mock --workspace "$PWD"
```

Do not put provider secrets in command-line flags. For provider credentials and
server-side selection, use
[Choose models and providers](/features/sessions/choose-models.md). If you are
using a named or custom profile, pass `--profile <NAME>` (or your `--*-dir`
flags) before `providers` when checking or configuring credentials; see
[Use configuration profiles](./profiles.md).

## Provider is not configured or credentials are unavailable

### Inspect local provider state

For an embedded local server, run `mecatui providers` to inspect provider state
without revealing credentials. Run `mecatui providers setup` for guided setup,
or use `mecatui providers add PROVIDER` to define a custom provider and
`mecatui providers login PROVIDER` to add locally managed credentials. For an
OIDC provider on a host that cannot open a browser, use
`mecatui providers login PROVIDER --no-browser` and complete the displayed flow.

If the command reports an unknown provider, run `mecatui providers` and use the
exact configured ID. Custom provider IDs contain 1 to 63 lowercase letters,
numbers, or hyphens. They start with a letter, end with a letter or number, and
cannot use a built-in ID. For example, use `local-gateway` instead of `Local`,
`local_gateway`, or `local-`. Run `mecatui providers add local-gateway` to
define it.

After configuring a custom provider, select it for the embedded server:

```sh
mecatui providers set-default <PROVIDER_ID> <MODEL_ID>
```

Use the exact model ID accepted by the gateway. The provider ID and model ID are
different values.

### Distinguish provider and server login

`mecatui providers setup` configures model access. The built-in Anthropic,
OpenAI, OpenRouter, and OpenCode providers require API keys. `openai` uses an
OpenAI API key and bills your API account, so a ChatGPT Plus or Pro subscription
cannot sign in to it. To use a ChatGPT subscription, sign in to the separate
`chatgpt` provider with `mecatui providers login chatgpt`.

Custom-provider OIDC works only with an operator-configured gateway that exposes
the required OIDC details. `mecatui login ADDRESS` instead authenticates the
client to a remote Mecatl server; it does not configure that server's model
provider.

### Sign in with ChatGPT fails

Run `mecatui providers status chatgpt` to see whether the sign-in is missing,
signed out, or missing ChatGPT plan usage approval. Pass `--profile <NAME>`
before `providers` if you use a named profile. Sign-in times out after five
minutes. See
[Sign in with a ChatGPT subscription](/features/sessions/choose-models.md#sign-in-with-a-chatgpt-subscription)
for the commands and
[ChatGPT subscription credentials](/operating/mecated/configure-providers-and-storage.md#chatgpt-subscription-credentials)
for where the credentials live.

#### Sign in over SSH or without a browser

On a host that cannot open a browser, forward a fixed port from your local
machine, then run the login on the host:

```sh
ssh -L <PORT>:127.0.0.1:<PORT> <USER>@<HOST>
mecatui providers login chatgpt --no-browser --callback-port <PORT>
```

Choose an unused `<PORT>` from 1024 to 65535. Open the printed URL in your local
browser to finish sign-in. Forward to `127.0.0.1`, not `localhost`: `mecatui`
listens on the IPv4 loopback address only, and `localhost` can resolve to IPv6.

`--callback-port` is opt-in for forwarded sessions. By default (`0`), each
sign-in listens on a random free port, so another local process cannot claim the
callback port in advance. A fixed port gives up that protection. If the port is
in use, stop the process that holds it or choose another.

#### The keyring is locked or you need another credential store

When login or logout reports an unavailable key or an unreachable keyring,
unlock or start your OS keyring and retry. To move a keyring store to an
owner-only plaintext file, remove the local `chatgpt/` store directory, then run
`mecatui providers login chatgpt --credential-store=file`. Without the removal,
login refuses the flag because the store is pinned to its first backend. Any
process under your OS account can read a `file` store. For the directory
location and backend choices, see
[Choose where tokens are stored](/operating/mecated/configure-providers-and-storage.md#choose-where-tokens-are-stored).

#### Plan usage is not enabled

If sign-in reports that ChatGPT plan usage was not enabled, run
`mecatui providers login chatgpt` again and approve ChatGPT plan usage in the
browser. Until then, `chatgpt` is not chosen as the default provider.

#### Logout warns that revocation is unconfirmed

`mecatui providers logout chatgpt` always clears the local credentials. If it
warns that it could not confirm remote revocation, the local tokens are gone
but ChatGPT may still honor them. Revoke mecatl's access in your ChatGPT
settings.

### A custom model is listed but requests fail

Listing confirms only that the gateway advertised the model. Confirm that:

- the provider uses the API flavor implemented by the gateway;
- the selected model ID exactly matches the gateway's identifier;
- the credential grants access to that model; and
- the model and gateway support the request features they receive.

Run `mecatui providers status <PROVIDER_ID>` to check local configuration, then
inspect the gateway logs for its rejection. If the provider cannot report a
context window, configure the exact value under
`models.context_windows.<provider-id>.<model-id>` or restore live model
discovery. See
[Choose models and providers](/features/sessions/choose-models.md#set-up-a-local-provider).

Chat can fail with `context window unavailable` even when the same credential
works for chat completions: a custom provider's context window is learned by
fetching its live model list, and some OpenAI-compatible gateways authorize or
implement that listing endpoint differently from the completion endpoint. Check
the server's startup log for `live model fetch failed` and its reported state,
and confirm that the credential has permission to call the gateway's
`GET /models` endpoint. Keep API keys out of command arguments and diagnostic
output.

### Recover OIDC credentials

`credential_store.oidc` is shared OIDC credential custody. With an environment
key, `credential_store.oidc.key.key_env` must name a value available to both the
login process and the server. You need the original value to read existing
encrypted credentials. If you cannot restore it, use a new credential home and
enroll the providers again. Do not overwrite the unreadable record.

For other OIDC failures, check the provider configuration, credential-store home
and key, issuer trust, and network and TLS settings:

- A callback conflict uses localhost port `8666`.
- An authorization failure requires a new browser flow.
- A rejected token requires checking its audience and scopes.
- During logout, an unavailable enrollment requires checking the provider
  configuration and `mecatui providers status PROVIDER`.

The
[provider configuration guide](/operating/mecated/configure-providers-and-storage.md#configure-providers)
and [credential store reference](/reference/configuration.md#credential_store)
describe the supported schema.

### Protect API keys

API-key credentials can come from the environment or a provider-credentials YAML
file selected by `--api-key-file`. Do not put provider secrets in command-line
arguments, settings YAML, prompts, or logs.

A connected client cannot enroll a remote server's providers.
`mecatui login ADDRESS` authenticates the client to that server; ask its
operator to configure provider credentials. ToolHive manages its own LLM
credentials through the `thv llm` commands.

## Server connection or login fails

Identify the failure before changing the client configuration:

- **Connection failure:** confirm the address, network path, and that the
  operator started the server.
- **Authentication failure:** obtain the right bearer token or identity
  credential from the operator; changing a local client setting cannot change
  server auth.
- **TLS verification failure:** remote targets use verified TLS automatically;
  use `--tls-ca` when the server uses a private CA. `--tls=false` is an explicit
  plaintext downgrade for controlled testing, not a verification fix. Do not use
  `--insecure` except in controlled testing.

A bearer token is allowed over plaintext loopback, but `mecatui` refuses it over
explicit non-loopback plaintext. Saved OIDC authentication always uses verified
TLS, even for loopback. See [Connect to a server](./remote-servers.md) and the
operator [server flag reference](/reference/server-cli.md#mecated-serve).

If `mecatui login` reports `storage_unavailable`, follow the stage-specific
action in the same message. An issuer CA read failure means checking the login
`--tls-ca` path and file permissions. A keyring failure means unlocking or
enabling the OS keyring. Registry, encrypted-store, or config-directory failures
mean checking the ownership and permissions of the Mecatl authentication
directory under your XDG config home.

## The workspace is missing or unexpected

For an embedded session, `--workspace` is the local checkout. For a connected
session, the server configures the workspace in its own filesystem. Ask the
operator which paths are available. See
[Connect the client](./remote-servers.md#connect-with-a-bearer-token).

## A provider error says retrying will not help

A permanent provider rejection or context-window overflow will not succeed when
you retry the same request unchanged. Start a new session, or change the request
or model as directed. Retry transient connection and service failures. For
recovery details, see
[Session states and continuation](/features/sessions/start-and-resume-sessions.md#session-states-and-continuation).

## A session will not resume

Use `/sessions` or `mecatui sessions` to inspect what the server has stored. An
exact resume reports why a chat is not eligible; `--resume-latest` skips
ineligible or unreadable entries. Verify that you reached the same server and
that its storage still has the session, then ask the operator about storage,
retention, or leases. Do not create a replacement session if you need the
original transcript. See [Sessions](./sessions.md) and
[session storage operations](/operating/session-storage-operations.md).

## A debug command cannot open its target

`mecatui debug TARGET` and `mecatui connect ADDRESS debug TARGET` require the
same store and caller authorization as the target. If a short handle is
ambiguous, open `/session`, copy the full ID, and use it as `TARGET`. Missing
and unauthorized targets are both reported as not found. Confirm the server,
identity, and session ID. A stored debug session also fails if its target or
debug support is unavailable after a restart.

Debug views depend on retained event-log evidence and report when evidence is
unavailable or incomplete. Use the transcript for conclusions about the
conversation. Network evidence contains sanitized failure categories and retry
decisions instead of raw errors, URLs, headers, bodies, prompts, tool arguments,
or credentials.

## Enable client debug surfaces

Start `mecatui` with `--debug`, or set `MECATUI_DEBUG=1` when the flag is
omitted. Debug mode enables the mouse-coordinate footer, steer correlation,
keymap-resolution diagnostics at startup, compact guardrail success diagnostics,
and debug-only local commands such as `/debug-ask`. These surfaces are off by
default.

Normal conversation output hides guardrail checks that completed successfully
and allowed an action or released a result. Press `f9` (or your configured
`ExpandConversation` binding) to reveal them, or
[keep them visible](./customization.md#show-benign-guardrail-notices).
`--debug` always shows them, with the review's technical metadata.
Stored-session transcripts use the same visibility rules.

Warnings, unresolved reviews, checker outages, and unknown states remain
visible. A warning's explanation updates its existing entry when available; a
review that needs your decision shows the explanation in its approval prompt. An
unavailable or expired explanation does not imply a security finding. Check the
displayed outcome to see whether the action stopped, the result was withheld, or
work continued. See
[guardrail approvals](/features/security-and-execution/permissions-and-posture.md#guardrails)
for the available choices.

An explicit `--debug=false` overrides the environment. Debug mode is client-only
and does not change server configuration or the operational log level.

## Find diagnostics

In embedded mode, `mecatui` writes operational diagnostics to
`$XDG_STATE_HOME/mecatl/mecatui.log`, falling back to
`~/.local/state/mecatl/mecatui.log`. One process holds that log at a time. A
second instance writes to a per-process sibling beside it, named with its
process ID as in `mecatui.4821.log`, and prints that path to stderr at startup
so no instance loses its diagnostics. Use `--diagnostics-log` to name each
instance's file yourself, or `--quiet` to disable the log. At startup, `mecatui`
reduces an oversized log to its most recent 10 MiB. An unsafe path disables
logging without changing the existing file.

Use `/diagnostics` to send a concise, sanitized bug-report snapshot through the
normal prompt path. It includes build identities, the active profile label
(`default`, profile name, or `custom`, without local filesystem paths),
available display information for the connection target and active provider, a
compact capability snapshot currently advertised to the client, and whether a
Converse stream is currently attached. It excludes credentials, local paths, TLS
and authentication settings, raw errors, and other configuration. A `mecatui
connect` client does not write an equivalent local server log; inspect the
remote server's operator logs instead.

## Related information

- [Connect to a server](./remote-servers.md) for authentication and TLS options.
- [Manage sessions](./sessions.md) for resume and debug workflows.
