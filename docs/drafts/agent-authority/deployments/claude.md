# Hosted Claude Managed Agents

Anthropic issues the [Workload Authorization Grant (WAG)](https://platform.claude.com/docs/en/managed-agents/accept-workload-authorization-grants). Acme receives it at its OAuth authorization server. The agent acts for itself, not for a user.

## Registration and identity flow

Acme verifies ownership of the tenant's (Anthropic customer's) exact Anthropic issuer URL before enrolling it. To recognize its payments reviewer, Acme associates the issuer and subject with the reviewer, never the agent's display name.

```mermaid
sequenceDiagram
    participant A as Anthropic
    participant S as Acme OAuth server
    A->>S: POST /token with signed WAG and requested resource
    S->>S: Check enrolled issuer, signature, type, audience, times and replay
    S->>S: Resolve issuer and subject within the tenant
    S->>S: Check resource and scope policy
    S-->>A: Return resource-specific access token if allowed
```

## Pressure test

An inline agent and the session agent share the session agent's ID in the grant. Acme cannot distinguish their executions. The `jti` distinguishes grants, not executions.

## Trial: suspend one Claude agent across two authorization servers

Compare each server's local enrollment with a shared Directory lookup. Anthropic sends each server its own audience-specific WAG. Each server verifies its grant locally, then checks whether the verified tenant, issuer and subject still map to an active reviewer—reusing Directory in SEP rather than duplicating bindings or adding an Agent Authority lookup.

1. Allow the reviewer to read through both servers. Have each gateway refuse a merge under Acme's local ceiling, without assuming access to Claude's definition.
2. Suspend the reviewer's binding once. Both servers must refuse fresh grants within the agreed withdrawal window, and during a SEP Directory outage PAS must fail closed for Claude agent bindings once stale past that window rather than reusing the human-user connector outage fallback. If already-issued access tokens can outlive that window, test gateway or resource-server invalidation separately: AS suspension alone only blocks fresh grants. Keep an unrelated reviewer active as a control.
3. If both servers meet those requirements through Directory, no separate Agent Authority is needed. Each server requires its own audience-specific WAG. Neither requires an additional grant exchange, a local workload credential or a Mecatl session. See [Hosted Claude acceptance criteria](acceptance.md#7-hosted-claude-managed-agents-directory-boundary-case) and [hosted-agent architecture boundaries](../architecture.md#hosted-agents-and-workload-authorization-grants).
