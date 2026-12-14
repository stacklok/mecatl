---
slug: /features/skills-commands-and-soul
sidebar_position: 210
title: Skills, commands, and soul
description:
  Shape Mecatl runs with reusable skills, slash commands, and a durable persona.
---

# Skills, commands, and soul

Choose the type of reusable guidance that fits your goal:

- **Skills** bundle reusable instructions. The model sees their metadata and
  loads the full `SKILL.md` body when it activates a skill.
- **Slash commands** are templates that expand a prompt before the run. They can
  be file-backed, skill-backed, or supplied by a remote content source.
- **Soul** is a user-scoped, read-only persona fragment that describes the
  agent's identity and style.

All three steer the model without changing tool permissions. Mecatl withholds
repository-provided guidance until you trust the project.

## Availability

`mecated` and `mecatui`'s embedded server support all three sources. `mecak8s`
supports skills and soul but does not expose file-backed slash-command
configuration. Engine embeddings can configure each source. A connected
`mecatui` uses the remote server's sources.

## Skills

A skill is a directory containing `SKILL.md`:

```text
skills/
└── deploy/
    ├── SKILL.md
    └── references/
        └── api.md
```

The file starts with YAML frontmatter and then contains the instructions:

```markdown
---
name: deploy
description: Deploy a service safely and verify its rollout.
license: Apache-2.0
compatibility: mecatl >= 0.1
metadata:
  owner: platform
allowed-tools: 'Read Grep Shell'
---

# Deploy

Explain the deployment procedure here.
```

`name` is the activation key, and `description` helps the model choose the
skill. The other fields are advisory metadata. `allowed-tools` does not grant
permission; every tool call still follows the permission policy.

### Where skills are discovered

Skills are opt-in. Configure one or more explicit directories with
`--skills-dir` (repeatable), or enable the conventional locations with
`--skills-conventional`:

|Tier|Location|Admission|
|-|-|-|
|Explicit|each `--skills-dir`|operator-configured; always admitted|
|Project|`<workspace>/.mecatl/skills`, `<workspace>/.claude/skills`|requires project trust|
|User|`$XDG_CONFIG_HOME/mecatl/skills`, `~/.claude/skills`|user-owned; always admitted|

Explicit directories have higher precedence than conventional sources. With no
source configured, the `Skill` tool is disabled. A malformed `SKILL.md` is
skipped with a diagnostic; one bad skill does not prevent valid skills from
loading. Skills are resolved once when the server is built, so changing a file
during a process does not change that process's catalog.

User and explicit skill directories follow top-level directory symlinks, using
the symlink name as the skill's activation key. Mecatl admits those skills at
the configured tier's trust level, even when a symlink points into a repository
you open as a workspace. Project-tier skill directories skip top-level symlinks,
and bundled asset discovery inside a skill directory ignores symlinks.

Activate a skill through the tool by name. The result contains the body and a
logical inventory of bundled assets. Assets are not filesystem paths and are not
materialized or executable. To read one textual asset, call the tool again with
its logical name:

```json
{ "name": "deploy", "asset": "references/api.md" }
```

Do not tell a model to use `Read` on a skill directory or to execute a bundled
`scripts/` file. If a workflow needs a real file, it must create or obtain it in
the workspace through an ordinary, permission-governed step.

## Slash commands

Enable file-backed command expansion with `--commands-dir`, or use
`--enable-commands` to enable the conventional directories:

```text
<workspace>/.mecatl/commands
<workspace>/.claude/commands
```

Each command is a `<name>.md` template. Mecatl strips leading YAML frontmatter
and substitutes these placeholders:

- `$ARGUMENTS`: the trimmed argument text after the command name, preserving
  internal spaces, quotes, and newlines;
- `$1`, `$2`, and so on: whitespace-split positional arguments.

When you pass arguments to a template and no placeholder receives a value,
Mecatl appends them after the expanded body as `ARGUMENTS: <ARGS>`. For
example, invoking `.mecatl/commands/review.md` as `/review src/api.go`
substitutes the path into the template, and invoking a skill without
placeholders as `/handoff resume` appends `ARGUMENTS: resume` after its body.
An unknown slash command passes through unchanged.

Every discovered skill is also available as `/<skill-name>`. This expands the
skill body directly, using the same placeholder and argument-appending rules as
a file-backed command. For oversized skills, Mecatl applies the 25,000-byte
skill payload cap before appending `ARGUMENTS: <ARGS>` so trailing arguments
are retained. Use the tool path when the model needs to inspect the asset
inventory. Use the slash-command path to start a named workflow directly.
Neither path loads asset contents automatically.

Expansion precedence is first-match-wins:

1. local command files;
2. skills;
3. remote command-source templates;
4. MCP prompts.

A local command therefore shadows a same-named skill, and a skill shadows a
same-named remote command. Project command directories are withheld until the
workspace is trusted. An explicit `--commands-dir` is operator-supplied.

## Soul: a read-only persona

The default user soul is `$XDG_CONFIG_HOME/mecatl/soul.md` (normally
`~/.config/mecatl/soul.md`). Use `--soul-file` to select another file, or
`--no-soul` to disable it. The soul is injected as a fenced turn-0 data message;
it is not a tool, and the agent has no write path to it.

Loading is fail-soft. A missing, empty, unreadable, oversized, or
injection-flagged soul contributes no fragment rather than aborting a run. A
user soul wins over a project soul at `<workspace>/.mecatl/soul.md`; the project
soul is loaded only when project trust is enabled.

### Drift protection

Mecatl records the SHA-256 of the cleaned soul body in a sidecar next to the
file, for example `~/.config/mecatl/soul.md.sha256`:

- the first load establishes a trust-on-first-use baseline;
- a changed soul logs a warning and still loads by default;
- `--approve-soul` accepts the current content by rewriting the baseline;
- `--soul-strict` withholds a drifted soul until it is approved.

Drift protection detects unexpected edits but does not restore an old copy. The
agent cannot modify either the soul or its baseline.

## Trust and deployment limitations

Project skills, commands, and souls are repository-controlled steering content.
They are withheld from an untrusted workspace. Use project trust only when you
are prepared to admit the repository's instructions and related project-tier
configuration. The same trust decision also controls project rules and named
agent definitions; there is no separate skill-only trust switch.

For a remote deployment, content sources can be supplied by a driver:

```sh
mecated serve \
  --skill-source-url 127.0.0.1:7443 \
  --soul-source-url 127.0.0.1:7443 \
  --command-source-url 127.0.0.1:7443
```

A remote skill source replaces local discovery and is loaded at startup. A
remote soul source fills the user soul slot. A remote command source works
alongside local commands and is queried when used. Configure driver TLS and
authentication as described in the [settings guide](/operating/settings.md); use
only drivers you trust.

The legacy `SkillDraft`/`mecated skills promote` path is a quarantine workflow,
not automatic publishing. A drafted skill is not active in the writing session.
An operator must review and promote it into an active directory, and it takes
effect after the next server start. Keep the quarantine outside the workspace
and separate from active skill directories.

## Next steps

- [Project instructions and rules](/features/agent-behavior/project-instructions-and-rules.md)
- [Named agents](/features/agent-behavior/named-agents.md)
- [Permissions and posture](/features/security-and-execution/permissions-and-posture.md)
