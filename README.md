# tokitoki-cli

The engine behind [Tokitoki](https://tokitoki.dev): one static binary that
scans the local data of your AI coding agents, Claude Code, Codex, GitHub
Copilot, Gemini CLI and [a dozen more](#supported-tools), and uploads their
token usage and cost to your dashboard, grouped by project and shown next to
your coding time.

Runs once per invocation, or continuously as an OS service. No daemon, no
runtime, no config file to write.

## Install

Download a binary from the
[releases page](https://github.com/tokitoki-dev/tokitoki-cli/releases) for
macOS, Linux, or Windows (amd64 / arm64), or build from source:

```sh
make build
./bin/tokitoki version
```

Every release ships a `checksums.txt`; verify with `sha256sum --check`.

The Tokitoki desktop apps and editor plugins bundle this CLI, so you only
need to install it yourself for headless machines or scripting.

## Usage

```sh
# Save your API key (from https://tokitoki.dev/settings).
tokitoki set key <API_KEY>

# Scan and upload once.
tokitoki

# Or keep it running in the background.
tokitoki service install
tokitoki service start
```

```text
sync [OPTIONS]                Scan and upload usage (default command)
service <action>              install | uninstall | start | stop | restart | status
set key <API_KEY>             Store API key
set hostname <NAME>           Name this machine on the dashboard
get key | hostname | dashboard-url  Retrieve settings
verify key [<KEY>]            Test an API key
stats [--days N]              Local usage stats as JSON
upload enable | disable       Turn uploading on or off
update                        Install the latest version
version                       Show version
```

Run `tokitoki help <command>` for details.

Options:

```text
--provider-dir PROVIDER=DIR   Scan a specific provider directory; repeatable
--interval DURATION           Sync interval in service mode
--check-update                Self-update after the sync
```

Set `TOKITOKI_NO_TELEMETRY=1` to disable the anonymous install ping.

Every run that does work is recorded in `~/.tokitoki/log/tokitoki.log` — JSON
lines, rotated at 5 MB with one backup kept. When a sync misbehaves, that file
is the first thing to look at: each run logs when it started and finished,
what the scan found, what each upload batch returned, and any failure at the
level it deserves. Local lookups (`get`, `project`, `data-dir`, `server-url`)
are recorded only when they fail.

Everything Tokitoki keeps is under `~/.tokitoki`, and nothing else is:

```text
bin/tokitoki              the CLI every Tokitoki client shares
config/api_key            your API key
config/hostname           only if you set one
data/tokitoki.db          events, the upload queue, and what is remembered between runs
log/tokitoki.log          the run log, and one rotated backup
log/crash.log             a crash's trace, until the next run moves it into the log
state/tokitoki.lock       held while scanning
state/upgrade.lock        held while updating
state/upload-disabled     only while uploads are switched off
```

Events are kept for 90 days from when they happened, which is also the longest
window `tokitoki stats` reports. Once a day a sync drops older ones that have
been sent, returns the space to the disk, and removes files an older version
left behind. Events not yet sent are never dropped.

The log's `ERROR` lines — and only those — are forwarded to your Tokitoki
server, so that an install which has stopped uploading can say why. `ERROR`
is reserved for faults the server cannot see for itself: the local queue will
not open, a provider's files cannot be read, a run crashed or was killed. A
report carries the line, the few lines the same run logged before it, and for
a crash the stack trace; your home directory is replaced with `~` first, though
a path beneath it can still name a project or file. It is sent with your API
key when one is set, at most once every ten minutes, and a fault that keeps
happening is reported once a day with a count. This is part of the upload
service rather than telemetry, so `TOKITOKI_NO_TELEMETRY` does not govern it;
`tokitoki upload disable` does — with uploading off, nothing leaves the
machine.

Every uploaded event is labelled with this machine's hostname (without its
domain), so the dashboard can split time by machine. `tokitoki set hostname
<NAME>` overrides it; `TOKITOKI_HOSTNAME` in the environment overrides both,
for containers and CI runners whose hostname is a random id.

On Linux the service is a systemd timer. Run `service install` with `sudo`
on servers to install system units that survive reboots; without it, a user
unit is installed. macOS and Windows use launchd and Windows services.

## Supported tools

Claude Code (including the Code sessions the Claude desktop app runs on
your computer), Codex, GitHub Copilot, Gemini CLI, Kimi, Qwen, OpenClaw, Pi,
Amp, Droid, Kilo, Hermes, Codebuff, OpenCode, Goose, WorkBuddy, Antigravity, Cursor (Grok Build). Default directories are
scanned automatically; use `--provider-dir` to add or override one.

## Project names

By default a project is the repository the work happens in, whichever
editor or agent reported it: an agent that `cd`s into `apps/web/src`, an
editor opened on a monorepo package, and a Git worktree all count toward
the repository around them. Outside any repository the project is the folder
the editor or agent was opened in. A repository at your home directory (a
dotfiles repo) only claims home itself and its dot-folders, so `~/workspace`
and the like are never filed under it. `tokitoki project --project-folder DIR`
shows what a folder resolves to.

To pin a stable name across machines and editors, add a `.tokitoki` file to
the project root:

```text
customer-portal
release/2026
```

Line one is the project name, line two (optional) the branch. `{project}`
expands to the repository's name (Git, Mercurial, or Subversion), e.g.
`my-company/{project}`.

Without that second line, the branch comes from the Git checkout itself: the
one it had checked out when the work happened, read from its reflog. Editors
and AI agents get the same answer, whatever branch an agent's own log claims.

## Other clients

[VS Code](https://github.com/tokitoki-dev/tokitoki-vscode) ·
[macOS](https://github.com/tokitoki-dev/tokitoki-macos) ·
[Windows](https://github.com/tokitoki-dev/tokitoki-windows). All of them
bundle this CLI. The overview lives at
[github.com/tokitoki-dev](https://github.com/tokitoki-dev).

## Development

Work on `dev`; releases are tagged from `main`. See
[RELEASING.md](RELEASING.md).

Every build reports to `https://tokitoki.dev` unless its data directory holds
`config/server_url`, a file with one URL in it. Local builds keep state in
`~/.tokitoki-dev`, so point them at a development server with:

```sh
echo http://localhost:9093 > ~/.tokitoki-dev/config/server_url
```

Check with `tokitoki server-url` and `tokitoki data-dir`.

## License

[Apache License 2.0](LICENSE)
