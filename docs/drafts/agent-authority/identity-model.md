# Identity model

Payments and Infrastructure use the same code reviewer configuration. Payments needs to suspend its reviewer without stopping Infrastructure's. That makes the configuration a poor identity for either team.

| Concept | Example | What it tells you |
|---|---|---|
| Agent definition (`AgentDef`) | `code-reviewer@v3` | Which configuration and declared tool limits the trusted source describes (in Atrium, an immutable Agent template version). Never a principal. |
| Agent principal | `ap_456` | Which logical agent the organization governs, budgets and audits across executions (in SEP, Directory's `AgentPrincipal`). |
| Agent instance | `ag_123` | Which runtime registration pins the definition revision and maximum canonical MCP `(server, tool)` permissions across runs and credential renewals. |
| Workload | `uid_7` | Which process or execution environment authenticated. |

In SEP, external hosted agents (such as AgentCore, Entra Agent ID and Claude Managed Agents) use only `AgentPrincipal`. `AgentDef`-driven runtimes (such as Atrium/Mecatl or a sandbox loading registry definitions) layer `AgentDef` and `AgentInstance` on top of `AgentPrincipal`: tokens carry the logical principal in `act` for Directory grants, budgets and metering, plus an optional verified `instance_id` parsed by `toolhive-core` (and preserved by `sep-auth`) for session binding, sibling isolation and instance retirement rather than audit alone.

## When can a template identify a principal?

A tenant can map a trusted source's template ID to one principal if all uses share grants and suspension. Here the source must distinguish the two reviewers. If it supplies only the shared template ID, the verifier must reject the ambiguous lookup. A display name cannot resolve it.

| Reviewer | Principal | Instance | Definition | Workload |
|---|---|---|---|---|
| Payments | `ap_456` | `ag_123` | `code-reviewer@v3` | `uid_7` |
| Payments | `ap_456` | `ag_789` | `code-reviewer@v3` | `uid_7` |
| Infrastructure | `ap_987` | `ag_456` | `code-reviewer@v3` | `uid_8` |

Suspending `ap_456` blocks access through both Payments instances. A user who delegates permission to comment to `ag_123` gives no such permission to `ag_789`, even if it replaces `ag_123`. Each [registration](registration-and-lifecycle.md) gets a fresh instance ID. Renewing a credential cannot raise the [registered maximum](agent-definitions.md), which grants no access by itself.

## What identifies an instance?

The Agent Authority verifies which instances `uid_7` can represent. Its workload credential alone proves neither which instance initiated a call nor that a user delegated access. If the harness can act for either instance, the verifier relies on the harness for attribution. If the assignment requires broker-mediated verification, the verifier must reject a failed broker check rather than accept the credential on a direct workload path.

A standalone instance can exist without an organizational principal. Conversely, a [hosted issuer](deployments/claude.md) can identify a principal without distinguishing executions. In that case the verifier must deny calls that require instance-specific permissions. Two grant IDs distinguish grants, not instances.

See the [identity model and scenarios](identity.modelith.yaml).
