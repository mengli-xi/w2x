# w2x

`w2x` is a Whistle CLI for Agent-driven mobile traffic capture and rewrite tests.
Use it to run an Android or iOS test against a reusable proxy Session, change rules, and collect request evidence.
Traffic comes from Whistle's retained cache; w2x does not keep a second body cache.

## Requirements

- macOS or Linux, on arm64 or amd64.
- Node.js and npm on `PATH`. `w2x setup` installs a private Whistle runtime, not Node.js.
- Supported runtime: Whistle **2.10.9** with starting **8.0.3**. Other versions are rejected.
- Optional Agent skill installation requires Node.js **>=22.20.0** and npm/npx.

## Install

```sh
curl -fsSL https://raw.githubusercontent.com/mengli-xi/w2x/main/install.sh | sh
```

The installer downloads the latest GitHub Release, verifies SHA-256, and installs `w2x` into `$HOME/.local/bin`.
It does not use sudo or edit shell configuration. Add that directory to `PATH` if prompted.
Pin a version or choose another directory:

```sh
curl -fsSL https://raw.githubusercontent.com/mengli-xi/w2x/main/install.sh | \
  W2X_VERSION=v0.1.0 W2X_INSTALL_DIR="$HOME/bin" sh
```

`W2X_VERSION` accepts `0.1.0` or `v0.1.0`; omit it for the latest release.
`W2X_INSTALL_DIR` defaults to `$HOME/.local/bin`.
For a mirror, set `W2X_DOWNLOAD_BASE` to its release-download base; see [release instructions](docs/release.md).
The installer needs curl or wget, tar, and sha256sum or shasum. It never skips checksum verification.

For a manual install, download your platform's `w2x_<version>_<os>_<arch>.tar.gz` and `checksums.txt`
from GitHub Releases for `mengli-xi/w2x`. For example, after downloading the darwin/arm64 package:

```sh
archive=w2x_0.1.0_darwin_arm64.tar.gz
awk -v name="$archive" '$2 == name' checksums.txt > selected-checksum.txt
shasum -a 256 -c selected-checksum.txt  # or: sha256sum -c selected-checksum.txt
# Continue only if verification succeeds.
tar -xzf "$archive"
mkdir -p "$HOME/.local/bin"
install -m 0755 w2x "$HOME/.local/bin/w2x"
w2x --version
```

To build from source, use `make build` with the Go version in `go.mod`.
See [development commands](AGENTS.md#常用命令) and [build documentation](docs/flavor.md).

## Quick start

```sh
w2x setup
w2x skills install  # optional: interactively select agents and Project/Global scope (terminal required)
# Automation: w2x skills install --agent claude-code --agent codex (add --project for cwd)
w2x session new ios-login --no-default-profile --no-global-plugins
w2x session status ios-login
# Copy the immutable Session UUID from the result:
export W2X_SESSION='<uuid>'
w2x rules add login '//api.example.test/login statusCode://401'
w2x traffic search 'd:api.example.test' --limit 10 --select summary --select url
w2x traffic wait 'd:api.example.test' --timeout 30s --select summary
```

Skill installs require Node.js >=22.20.0 and npm/npx. `--project` uses the current directory and requires explicit `--agent` IDs.
Interactive installs ignore upstream Agent-detection environment variables; file-based detection such as `/opt/.devin` can still force non-interactive behavior upstream.
Before interactive installation, w2x dismisses the optional one-time `find-skills` prompt on your behalf, equivalent to choosing No. If its lock cannot be safely updated, installation continues with a warning and the prompt may still appear. Explicit `--agent` installs do not change this preference.
After a project install, w2x removes only its own stale temporary-source entry from `skills-lock.json`; other entries and global locks remain managed by skills CLI. Check any cleanup warning before relying on the lock.

Configure the device to use the proxy address returned by `session status`.
HTTPS decryption also requires the device to trust Whistle's CA; w2x does not install device certificates.
For `traffic wait`, trigger the device action **after** its `ready` frame appears, from another terminal or Agent task.
It only observes new requests. A timeout is not proof that a request never happened.

A Session keeps running after the CLI exits. Use its UUID in `W2X_SESSION` to keep later commands on the same target.
`session stop <uuid>` preserves its state; `session start <uuid>` restarts it.
Use [profiles](docs/profile.md) for reusable rules and [Records](docs/round-lifecycle.md) for local rule activation.
Replay sends a real request again: check its effects and obtain authorization before using it.

## Commands

```text
w2x setup [--format json|text]

w2x session new <name> [--port <port>] [--req-cache-size <count>]
                       [--plugin <name> ...] [--no-global-plugins]
                       [--profile <selector> ...] [--no-default-profile]
w2x session start [name-or-uuid] [--port <port>] [--rebuild-rules]
w2x session stop [name-or-uuid]
w2x session status [name-or-uuid]
w2x session stats [name-or-uuid]
w2x session list
w2x session attach <name-or-uuid>
w2x session detach
w2x session kill <name-or-uuid> [--force]

w2x record create <name>            # alias: w2x record new <name>
w2x record list
w2x record status <name>
w2x record rounds <name>
w2x record start <name>
w2x record stop <name>
w2x record abort <name>
w2x record remove <name> [--force]

w2x profile create <level>/<name>
w2x profile remove <level>/<name> [--force]
w2x profile list
w2x profile show <level>/<name>
w2x profile save <level>/<name> [--merge]

w2x rules apply <json-file> [--merge] [--record <name> | --profile <level>/<name>]
w2x rules add <name> <rule> [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules update <name> <rule> [--priority <0-999>] [--record <name> | --profile <level>/<name>]
w2x rules remove <name> [--record <name> | --profile <level>/<name>]
w2x rules clear [--record <name> | --profile <level>/<name>]
w2x rules reset --record <name>
w2x rules list [--record <name> | --profile <level>/<name>]
w2x rules show <name> [--record <name> | --profile <level>/<name>]
w2x rules rebuild

w2x values add <name> [<value> | --file <path>] [--record <name> | --profile <level>/<name>]
w2x values update <name> [<value> | --file <path>] [--record <name> | --profile <level>/<name>]
w2x values remove <name> [--record <name> | --profile <level>/<name>]
w2x values list [--record <name> | --profile <level>/<name>]
w2x values show <name> [--record <name> | --profile <level>/<name>]

w2x traffic search [filter] [--select <field> ...] [--limit <count>]
w2x traffic wait <filter> [--select <field> ...] [--count <count>] [--timeout <duration>]
w2x traffic detail <traffic-id> [--select <field> ...]
w2x traffic replay <traffic-id> [--select <field> ...] [--no-wait]

w2x skills get [--file <relative-markdown-path>] [--format json|text]
w2x skills install [--agent <id> ...] [--project] [--format json|text]
```

`w2x <command> --help` is the authority on flags and defaults.
Session selectors resolve from an explicit positional argument, then `W2X_SESSION`, then the nearest workspace attachment,
where supported. `session kill` always needs an explicit target.

## Output and exit codes

JSON is the default. Use `--format text` for people and `--format ndjson` for supported streams.
`W2X_FORMAT` supplies a default when no format flag is given.
`traffic wait` defaults to NDJSON and rejects JSON; unary commands reject NDJSON.
Before a stream starts, errors go to stderr with stable codes and recovery hints.
A running NDJSON stream reports failure in its final frame; it may already have emitted items.
See the [output contract](docs/COMMANDS.md) for envelopes and stream frames.

- **0**: success, help, version, or a normal `traffic wait` timeout.
- **1**: operational, internal, or output failure.
- **2**: invalid usage, parsing, or unsupported format.

## Where state lives

```text
~/.w2x/
├── profiles/                    # global reusable configuration (kept on uninstall)
├── sessions/<uuid>/              # state, rules, values, records, diagnostics
├── names/, workspaces/           # aliases and workspace attachments
├── locks/, operations/, receipts/, transactions/
├── personal/                    # personal-build local feedback and statistics
└── runtime/                     # private Whistle installation and observer state
```

Project profiles live in the nearest `.w2x/profiles/` above the working directory.
Whistle's own data uses `WHISTLE_PATH`, defaulting to `~/.WhistleAppData`; each Session has its own logical storage there.
[Diagnostics](docs/diagnostics.md) stay local; stop keeps them and kill deletes them with the Session.
State now lives directly under `~/.w2x`, not `~/.w2x/go-v1`. There is no automatic migration or legacy-path support: use the old version to stop or kill all Sessions before upgrading.
The state root must be a real directory owned by the current user. New roots use 0700; existing roots lose group/other permission bits without adding owner permissions or writing a separate diagnostic file. Symlinks, non-directories, wrong owners and missing owner access are rejected with `STATE_ROOT_UNSAFE`.

### Uninstall

First list your Sessions with `w2x session list`, then run `w2x session kill <uuid>` for each Session you own.
Resolve any incomplete kill before removing state. Do not stop unrelated Whistle instances or delete the shared Whistle data root.
Remove the optional skill with Node.js/npm still available. For a project install, run the remove command in that project directory without `-g` (add `-y` for non-interactive removal):

```sh
DISABLE_TELEMETRY=1 DO_NOT_TRACK=1 npx skills@1.7.4 remove use-w2x -g
rm "$HOME/.local/bin/w2x"  # use your chosen install directory if different
# Keep profiles; remove only w2x-owned state after every Session kill has completed.
for name in sessions names workspaces locks operations receipts runtime transactions personal; do
  rm -rf "$HOME/.w2x/$name"
done
```

Global and project profiles are kept. Remove them separately only if you no longer need that configuration.
No shell configuration was added by the installer.

## Documentation

- [Documentation index](docs/README.md) — Chinese design, maintenance, and recovery guides.
- [Command contracts](docs/COMMANDS.md) — flags, schemas, errors, and output guarantees.
- [Agent skill](skills/use-w2x/SKILL.md) — also available offline with `w2x skills get --format text`.

## License

[MIT](LICENSE). Copyright (c) 2026 mengli-xi.
