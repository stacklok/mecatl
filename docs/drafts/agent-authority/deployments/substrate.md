# Pi and kagent on Agent Substrate

Consider two possible deployments: Pi runs inside a Substrate actor, or an external kagent runtime asks an actor to execute work. In both examples the actor sends the outbound request. Neither assumes a native integration.

## Registration and identity flow

Acme's authorized control plane registers one actor incarnation as an instance of the Payments reviewer. The assignment binds the tenant and instance ID to the trusted cluster issuer, actor subject and UID. The gateway can resolve that assignment but cannot create or retire it. On a configured egress rule, [Substrate injects a bearer actor JWT](https://github.com/agent-substrate/substrate/blob/v1.0.1/docs/guides/actor-jwts.md) (no proof of key possession and no built-in revocation before expiry).

```mermaid
sequenceDiagram
    participant A as Actor running Pi or a remote executor
    participant G as Substrate egress gateway
    participant V as Acme gateway / verifier
    participant I as Agent Authority
    A->>G: Send request
    G->>V: Forward with bearer actor JWT
    V->>V: Verify issuer, signature, audience, times and actor class (reject worker tokens)
    V->>I: Resolve tenant, verified subject and UID on the direct path
    I-->>V: Return matching active instance and registered limits
    V->>V: Check requested operation against limits and local policy
```

## Pressure test

A replacement actor keeps the same name and subject but gets a new UID. Because Substrate's egress gateway caches actor tokens by name, a cached bearer token can keep presenting the retired UID even after replacement, and the same cluster keys also sign worker-for-actor tokens. Acme must retire the old assignment, reject worker tokens and register the approved replacement UID under a fresh instance ID. Neither the name nor token expiry establishes current membership.

## What would an Agent Authority add?

A single gateway or verifier can track assignments locally. An [Agent Authority](../architecture.md#independently-authenticated-workloads) shares replacement, retirement and definition-ceiling decisions across verifiers. If several agents share a remote executor, its actor JWT alone cannot identify the initiating kagent agent or a particular job; multi-initiator attribution requires executor-side job isolation plus an unguessable per-job proof token bound to the dispatch record, executor incarnation and operation, or the verifier must fail closed. See the [Substrate and kagent acceptance cases](acceptance.md#4-pi-inside-substrate).
