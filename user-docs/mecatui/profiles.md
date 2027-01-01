---
sidebar_position: 9.5
title: Use configuration profiles
sidebar_label: Configuration profiles
description: >-
  Isolate mecatui settings, credentials, and sessions in profiles with
  --profile or custom directories.
---

# Use configuration profiles

Use `mecatui` configuration profiles to keep separate sets of settings,
provider credentials, saved remote logins, sessions, and memory on one machine.
Each profile stays isolated from your default setup so you can separate work,
personal, or test environments.

## Use a named profile

Pass `--profile <NAME>` to select a named profile. Profile names contain 1 to
63 lowercase letters, digits, `_`, or `-`, and must start with a letter or
digit.

1. Run guided provider setup for the new profile:

   ```sh
   mecatui --profile work providers setup
   ```

1. Start `mecatui` with the same profile in your project:

   ```sh
   mecatui --profile work --workspace "$PWD"
   ```

Passing `--profile default` selects the default profile layout directly and
never creates a `profiles/default` directory.

If you start `mecatui --profile <NAME>` in an interactive terminal before
configuring a provider for that profile, `mecatui` offers to run guided
provider setup and then continues into the TUI. Declining leaves the profile
directory untouched. Non-interactive launches, `--prompt`, `--prompt-file`,
`sessions`, `debug`, and `--mock` skip the prompt and print the profile-scoped
setup command if no provider is available.

### Place profile flags before subcommands

For `providers`, `login`, and `logout`, place `--profile` (or custom directory
flags) before the command word:

```sh
mecatui --profile work providers status
mecatui --profile work login <ADDRESS>
mecatui --profile work logout <ADDRESS>
```

For bare `mecatui`, `sessions`, `debug`, and `connect`, you can place profile
flags either before or after the command word, as long as each selector appears
once.

## Use custom profile directories

When you want a profile stored at explicit paths, such as inside a test fixture
or mounted volume, pass `--config-dir`, `--state-dir`, and `--data-dir`
together:

```sh
mecatui \
  --config-dir /path/to/profile/config \
  --state-dir /path/to/profile/state \
  --data-dir /path/to/profile/data \
  providers setup
```

You must supply all three directories (from CLI flags, `MECATL_*_DIR`
environment variables, or a mix of both), and you cannot combine them with
`--profile`. `mecatui` canonicalizes each path to an absolute, symlink-resolved
location and rejects dangling symlinks.

When `mecatui` writes `settings.yaml` or `auth.yaml`, it creates any missing
directories with `0700` permissions. If you pre-create `--config-dir`, give it
`0700` permissions owned by your user and avoid symlinks along the path:

```sh
mkdir -m 0700 -p /path/to/profile/config
```

## Select a profile with environment variables

Each profile flag has a matching environment variable for shell sessions or
wrapper scripts:

|CLI flag|Environment variable|Purpose|
|-|-|-|
|`--profile <NAME>`|`MECATL_PROFILE`|Select a named profile (or `default`).|
|`--config-dir <PATH>`|`MECATL_CONFIG_DIR`|Custom config directory.|
|`--state-dir <PATH>`|`MECATL_STATE_DIR`|Custom state directory.|
|`--data-dir <PATH>`|`MECATL_DATA_DIR`|Custom data directory.|

CLI flags override environment variables. Passing `--profile` on the command
line ignores `MECATL_*_DIR`, and passing any `--*-dir` flag ignores
`MECATL_PROFILE` while still reading any missing directories from
`MECATL_*_DIR`. When you pass no CLI selector, setting both `MECATL_PROFILE`
and any `MECATL_*_DIR` variable fails startup.

## What each profile isolates and shares

Named profiles store their files under three XDG roots (falling back to
`~/.config`, `~/.local/state`, and `~/.local/share` when `$XDG_*_HOME` is
unset):

|Directory|Named profile location|Stored files|
|-|-|-|
|Config|`$XDG_CONFIG_HOME/mecatl/profiles/<NAME>`|`settings.yaml`, `auth.yaml`, `soul.md`, `trust.yaml`, `usermodel/`, `skills/`, `agents/`, `rules/`, `agents-memory/`, and saved remote logins (`clientauth-*.json`).|
|State|`$XDG_STATE_HOME/mecatl/profiles/<NAME>`|`models.yaml`, `sessions/`, `provider-oidc/`, and `mecatui.log`.|
|Data|`$XDG_DATA_HOME/mecatl/profiles/<NAME>`|Per-project memory (`memory/`).|

Custom profiles use the same file layout rooted directly at your `--config-dir`,
`--state-dir`, and `--data-dir` paths.

A few host-wide client items stay shared across all profiles:

- `mecatui` UI settings and themes under `$XDG_CONFIG_HOME/mecatui/`
- Telemetry markers under `$XDG_STATE_HOME/mecatl/`
- The local ToolHive connection and microVM manager state

## Next steps

- [Choose models and providers](/features/sessions/choose-models.md#set-up-a-local-provider)
  to configure built-in or custom providers in a profile.
- [Connect to a server](./remote-servers.md) to save remote OIDC logins scoped
  to a profile.
- [Customize `mecatui`](./customization.md) to adjust shared keybindings,
  themes, and status-line layout.

## Related information

- [Configure Mecatl](/operating/settings.md) for how settings files and flags
  layer across local and remote deployments.
- [Configuration reference](/reference/configuration.md) for the complete
  `settings.yaml` schema.

## Troubleshooting

<details>
<summary>`providers`, `login`, or `logout` rejects `--profile` or `--*-dir`</summary>

Move the profile selector flags before the command word. For example, run
`mecatui --profile work providers set-default <PROVIDER> <MODEL>` instead of
`mecatui providers set-default <PROVIDER> <MODEL> --profile work`.

</details>

<details>
<summary>Writing settings or credentials to a custom `--config-dir` fails</summary>

`mecatui` refuses to write `settings.yaml` or `auth.yaml` into a directory that
is group- or world-accessible, owned by another user, or traversed through a
symlink. Run `chmod 0700 <CONFIG_DIR>` on a real directory you own and retry.

</details>
