# Threat model

*This chapter describes the intended architecture, not current implementation status.*

This chapter lists the attackers the design considers, what each can do, and which protections depend on where the broker runs. The [overview](README.md#deployment-and-threats) summarizes it.

## Deployment

The broker starts as modules inside the mecak8s process: broker core, AS-1, the agent-instance issuer, and the definition loader. Later these modules move together into one separate broker service. The protocol and token formats are the same in both deployments; what changes is which process holds the broker's keys, refresh tokens, and records. Starting inside mecak8s ships the protocol sooner. Moving out protects those keys, tokens, and records against a compromised mecak8s; it is not about hostile workspace code, which executor Pods already contain.

## Protections in both deployments

Some protections do not depend on where the broker runs:

- **Hostile workspace code** runs in executor Pods, behind the execution provider. In both deployments, executors get no broker credentials, no database credentials, and no network path to mecak8s internals or the key management service (KMS).
- **Anonymous traffic at AS-1.** AS-1's sign-in and discovery routes are reachable before sign-in. AS-1 serves and advertises only the endpoints sign-in needs, with no dynamic client registration. It rate-limits its anonymous routes with global limits, one for the token endpoint and one for the rest, because behind an ingress every user shares one peer address. Per-client limits belong at the ingress.
- **Anonymous traffic at the embedded AS-2.** The embedded gateway's authorization server is reachable before sign-in too: its token endpoint, its login routes for provider connections, its discovery and key-set routes, and Mecatl's connect link and its callback. It rate-limits them the same way as AS-1, with global limits, one for the token endpoint and one for the rest, and caps the size of each request's query and body. *Not yet enforced: until #2772 only `/oauth/authorize` is rate-limited, by ToolHive's cap of 10 pending authorizations per second per replica; only it and the connect callback cap their query's size.*
- **The connect link.** The link is the same for every user, and anyone can open it. Its client at AS-2 skips ToolHive's consent page, so a link forwarded to someone, or started by an attacker, connects the clicker's own providers under their own user. When their company IdP session is live and they approved the providers before, a link opened from outside a page, such as one the user clicks in a native app, the terminal or the address bar, needs no action from them at all. A web page of another site that sends their browser to the link, or straight to AS-2's authorization endpoint, gets ToolHive's consent page back: Mecatl adds `prompt=consent` to the connect client's authorization request when the browser's `Sec-Fetch-Site` header says it came from another site. A browser that sends no such header, and a proxy that strips it, are not covered. Each such sign-in creates the visitor's AS-2 user, or refreshes it and its stored provider tokens, bounded only by ToolHive's cap on pending authorizations until #2772 adds rate limits. The attacker gets nothing: the code goes to AS-2's own connect callback, and redeeming it needs the client secret, which never leaves the process. Mecatl redeems nothing from the sign-in. The [external consent link](implementation.md#external-consent-link) calls silent approval safe, unlike blanket admin pre-consent, only because AS-2 compares the signed-in user with the expected one. That comparison does not exist until #3049, so this exemption is the blanket kind. It is accepted because the only thing a wrong person can do through it is connect their own accounts under their own user: no client gets a token from the sign-in. A returning user who opens the link, forwarded or not, while their browser is signed in to a different provider account can replace the credentials stored for them at that provider, with no prompt when their company IdP session is live and that provider account already approved the app; their later gateway calls then act as that other provider account. Neither binding checks this: #3049 and the binding of the per-provider link check only the company identity of the person who signs in, never which provider account they pick. The replacement is not new: ToolHive's per-provider connect link, which the gateway turns on for gateway calls, already needs no sign-in, shows no consent page and has no such check, so it already allows it. What is new is a browser signed in to the company IdP as a shared or secondary account, which needed a click before: it connects the visitor's providers under that identity's user, so whoever signs in at AS-1 as that identity gets agent calls with those credentials. The stopgap assumes one person per company account. What is lost, for a link opened from outside a page, is the click that let a user notice a flow they did not start; this is accepted until #3049 binds the link to the user who asked. After that, a sign-in without a valid expected identity is refused, or loses the exemption and gets the consent page again; #3049 decides which, with where the binding attaches. A user who signs in with the wrong company account finds out on the retry, which AS-2 still refuses; see the shortcut on the [connect link](credentials-and-lifecycle.md#pauses-and-restart).
- **A prompt-injected agent** never sees or chooses credentials. Harness code attaches them, and the model supplies only tool names and arguments.
- **The harness holds no reusable gateway credential.** mecak8s's MCP client sends tool calls, but each access token the broker gives it is bound to one call the broker approved and is usable once. mecak8s holds no signing keys, refresh tokens, or provider credentials.
- **The user comes from a sign-in at AS-1**, not from a mecak8s report. mecak8s passes on the AS-1-signed access token once, AS-1 converts each token at most once, and every ID-JAG names the user from AS-1's record. Correct mecak8s code cannot name a user who did not sign in. An attacker running code in the process that holds AS-1's keys can, and while the broker runs inside mecak8s that process is mecak8s; see the first row of the table below.

## A compromised mecak8s

Where the broker runs matters against one attacker: someone with code execution in the mecak8s process. The table shows, for each threat, whether the attack works, is limited, or is blocked.

| Threat from a compromised mecak8s | Broker inside mecak8s | Separate broker service |
| --- | --- | --- |
| Act as any user, by signing an ID-JAG for a user who is not present | Attack works. The process holds AS-1's signing key and the broker's client key. In embedded mode, the attacker can reach every user connected to the gateway. In external mode, the attacker can reach only users with an approval at the gateway: users who approved Mecatl themselves, plus, if the gateway administrator turned on pre-approval, every user it covers. | Attack limited. mecak8s holds no keys. It can act only in broker sessions that are open and bound to its workload. A session ends when it closes, when its refresh token's hard expiry passes, when the user signs out everywhere, or when AS-1's upstream re-check revokes the user's grants. mecak8s can also open new sessions with fresh tokens from users who are using it now, and, through their schedule grants, sessions for any user with a live schedule, until each schedule's horizon. |
| Steal refresh tokens or signing keys | Attack works. A KMS stops the attacker from copying a key out. It does not stop the attacker from signing with the key while the attacker is inside the process. | Attack blocked, if the broker has its own database credentials and only the broker's service account can sign with its KMS keys. |
| Read users' provider tokens in embedded mode | Attack works, if the gateway store shares storage credentials with mecak8s. | Attack blocked, if the embedded gateway is its own deployment with its own credentials. |
| Tamper with broker and AS-1 audit records | Attack partly blocked. Records that are already in an external append-only store survive. Records on standard output that a collector has not yet read can be lost, but not changed. From then on, the compromised process can forge or suppress its own records. | Attack blocked for broker and AS-1 records, because mecak8s does not write them. This holds if the records go to an append-only store that mecak8s cannot write. |
| Report a false agent, parent, run, or root | Attack works. An attacker in the process can bypass the broker's checks and its records. | Attack limited. The report still cannot be verified, but it must pass the broker's consistency checks, is recorded where mecak8s cannot erase it, and must name a root-eligible definition. Once the authority work is in place, it cannot exceed the widest root-eligible ceiling. |
| Reuse a gateway access token for another call | Attack works, because the process holds AS-1's and the broker's keys and can obtain any token. | Attack blocked where the gateway enforces the per-call binding: a `V` serves only the call it names, once. A gateway that cannot enforce it accepts the `V` for any call until it expires, so its lifetime is kept to seconds. |
| Misreport a call's dispatch or outcome | Attack works. | Attack limited. The broker records the report as reported, and the vMCP's own record of each call, with the token's `jti` and operation ID, is the check on it. |

## What mecak8s reports

In both deployments, the broker trusts mecak8s to report these facts:

1. Which agent instance made a call.
2. Which loaded definition a session uses as its root.
3. Which instance created which child.
4. The run and delegation context.
5. Which open session a call belongs to.

Only mecak8s observes these facts: the agents are goroutines in its memory, and nothing outside the process can see which one is which. The broker cannot verify them; it checks that they are consistent. The acting instance must be registered to the session, a parent must belong to the same session tree and not be revoked, a delegation's links must line up, the run owner must match the grant in use, and a session's root must be a definition the operator made root-eligible. For fact 5, the broker checks the session against the user's token and the session's recorded owner. These checks catch mistakes, not a compromised mecak8s, which can report a consistent lie. The broker loads global definitions itself, so mecak8s cannot supply their content or ceilings, and audit records mark each fact that mecak8s reported.

A separate broker does not make these facts verifiable, but it makes its checks impossible to skip and records every report where mecak8s cannot erase it. Making them verifiable would need each agent in its own pod or sandbox, with attestation, which is outside this design.

The [authority work](implementation.md#order-of-work) limits what those reports can achieve. With ceilings set by the loader and capped by root eligibility, a compromised mecak8s cannot exceed the widest definition a session may use as its root, whichever agent it claims is acting. A run grant is a credential that AS-1 mints for one run, from a fresh access token the user sent. With run grants and a separate broker, a compromised mecak8s needs a fresh token from the user for each run, but it can still turn any request the user sends into a run of its choosing, one run per token, and scheduled runs keep their own authority. Only a key held by the client that signs each run's start would prevent that.

## What the split requires

A separate broker service delivers its protections only if the split is real:

- the broker has its own database, KMS permissions, and namespace;
- mecak8s cannot create pods, read secrets, or change configuration in the broker's namespace;
- mecak8s cannot write the broker's workload allowlist, trust bundle, or policy inputs;
- the embedded gateway is its own deployment.

While the broker runs inside mecak8s, the [modulith constraints](implementation.md#modulith-constraints) keep the later move a deployment change.
