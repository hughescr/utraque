# Running utraque on demand with launchd

utraque is not meant to be a resident daemon. On macOS, launchd binds and owns
the listening socket, and starts utraque only when a connection actually
arrives. After an idle period utraque exits; launchd keeps the socket and starts
it again on the next request. Nothing is running between sessions, and the
client never notices the gap.

```
  Claude Code ──connect──▶ 127.0.0.1:8317   (socket owned by launchd, always up)
                                │
                                │ first connection
                                ▼
                          launchd starts utraque
                                │
                                │ launch_activate_socket("Listener")
                                ▼
                          utraque adopts the socket and serves
                                │
                                │ 1h with no request
                                ▼
                          utraque exits; launchd keeps the socket
```

## What is in here

| File | What it is |
|---|---|
| `com.hughescr.utraque.plist.template` | The launchd agent, with `@PLACEHOLDER@` values |
| `install.sh` | Renders the template into `~/Library/LaunchAgents/` |
| `uninstall.sh` | Removes it again |

The label is `com.hughescr.utraque`, and the plist installs as
`~/Library/LaunchAgents/com.hughescr.utraque.plist`. It is a **LaunchAgent**
(per-user), not a LaunchDaemon: utraque reads the Codex credential out of your
own `~/.codex/auth.json` and must run as you.

## Install

```sh
go build -o bin/utraque ./cmd/utraque
deploy/install.sh --codex-executable codex
```

`install.sh` writes the plist and prints the `launchctl` command to run. It does
not load anything on its own — loading an agent changes what runs on your
machine, so that stays an explicit step (as does the printed `sudo` command for
[log rotation](#log-files-and-rotation)):

```sh
launchctl bootstrap gui/$(id -u) ~/Library/LaunchAgents/com.hughescr.utraque.plist
```

Pass `--load` if you would rather `install.sh` did the bootstrap for you (it
boots out any previous copy first).

Re-running `install.sh` is safe: identical input rewrites nothing and says
`unchanged`.

### Options worth knowing

This is a runnable command, not an annotated one — a comment after a line
continuation ends the command, so the options below carry their notes in prose:

```sh
(umask 077; openssl rand -hex 16 > ~/.utraque-token)

deploy/install.sh \
  --binary /usr/local/bin/utraque \
  --port 8317 \
  --node localhost \
  --idle 1h \
  --local-token-file ~/.utraque-token \
  --codex-executable codex \
  --log-level info --log-format json
```

`--binary` defaults to `./bin/utraque`, then whatever is on `$PATH`. `--port` is
the port launchd binds. `--node localhost` binds both loopback families.
`--idle` takes a Go duration, and `0` means never self-exit.

A shared secret is strongly recommended, and required off loopback (see below).
Generate it randomly, as above: the startup log shows the first four bytes of its
unsalted SHA-256, which is fine for a random token and guess-checkable for a weak
one. Without a secret, **any** local process can
spend the configured Codex subscription or DeepSeek prepaid balance and read
whatever local usage history and available provider quota or balance data the
provider report can collect. Anthropic requests and live Anthropic usage
readings still require the caller's own bearer credential. With a shared secret,
callers must send `X-Utraque-Token`, and the plist — which holds the secret — is
written mode `600`. Prefer `--local-token-file` (or `-` to read stdin, or the
`UTRAQUE_LOCAL_TOKEN` environment variable): `--local-token` still works, but
an argv value is visible in `ps` for as long as the script runs.

### DeepSeek and usage reporting

DeepSeek uses a prepaid API key. Put the plain key in a private file, restrict
that file to your account, and pass its path to the installer:

```sh
chmod 600 ~/.config/utraque/deepseek.key

deploy/install.sh \
  --local-token-file ~/.utraque-token \
  --deepseek-api-key-file ~/.config/utraque/deepseek.key \
  --codex-executable codex
```

The installer checks that the file exists and is readable, then records only
its absolute path as `UTRAQUE_DEEPSEEK_API_KEY_FILE`. It never reads, prints, or
copies the key. Keep the key file in place for the launchd agent; utraque reads
it when launchd starts the process.

Usage history runs `bunx ccusage@latest`, while live Codex quota uses `codex
app-server` and model discovery runs `codex --version` at startup and again
whenever the executable changes on disk. launchd
has a small system `PATH`, so record the executables you intend the service to
use rather than relying on your interactive shell:

```sh
deploy/install.sh \
  --local-token-file ~/.utraque-token \
  --deepseek-api-key-file ~/.config/utraque/deepseek.key \
  --ccusage-runner bunx \
  --codex-executable codex
```

When given a command name, the installer resolves it through the current
shell's `PATH` and stores the absolute path in `UTRAQUE_CCUSAGE_RUNNER` or
`UTRAQUE_CODEX_EXECUTABLE`. The application defaults remain `bunx` and `codex`
when these options are omitted.

`codex --version` runs with an allow-listed environment (the list is in the
README's *Configuration*), not the plist's whole environment, so utraque's
secrets never reach it. A Codex that needs another variable to start fails the
probe, although it works in your shell: record the real binary with
`--codex-executable`, or set `UTRAQUE_CODEX_CLIENT_VERSION` as described below.

A Codex CLI upgrade changes the automatically discovered catalog client version
without restarting utraque: before each catalog fetch it stats the recorded
`UTRAQUE_CODEX_EXECUTABLE` (following Homebrew's and npm's symlinks) and re-runs
`--version` when the file changed. The new version is picked up on the next
catalog revalidation after the five-minute TTL expires, which only happens when
a GPT request or a picker open reads the catalog, so an idle daemon keeps the
old list until then, and the first read after expiry still returns it while
the refresh runs in the background. A wrapper script that does not itself
change on upgrade is only re-checked hourly. `/healthz` shows the version in use as
`codex_catalog.client_version`. An explicit `UTRAQUE_CODEX_CLIENT_VERSION`
override bypasses discovery and does not track later CLI upgrades.

#### Codex-free launchd hosts

The installer has no arbitrary-environment or client-version option. If a host
deliberately has no Codex executable, first run the installer, then insert an
exact semantic version accepted by the Codex catalog into the generated plist
(do not use the literal word `latest`):

```sh
codex_client_version=0.153.4 # replace with an accepted version
plist="$HOME/Library/LaunchAgents/com.hughescr.utraque.plist"
plutil -insert EnvironmentVariables.UTRAQUE_CODEX_CLIENT_VERSION \
  -string "$codex_client_version" "$plist"
launchctl bootout gui/$(id -u)/com.hughescr.utraque 2>/dev/null || true
launchctl bootstrap gui/$(id -u) "$plist"
```

Use `plutil -replace` instead of `-insert` when changing an existing entry.
launchd reads job environment only when the job is loaded, so editing the plist
requires the bootout/bootstrap shown above. Re-running `install.sh` regenerates
the plist and drops this manual entry; add it again before loading the job.

Current ccusage releases also provide a native Rust executable. The recommended
macOS setup uses the [Homebrew ccusage formula](https://formulae.brew.sh/formula/ccusage),
which does not need Bun or Node at runtime:

```sh
brew install ccusage

deploy/install.sh \
  --local-token-file ~/.utraque-token \
  --ccusage-executable "$(brew --prefix)/bin/ccusage" \
  --codex-executable codex
```

This records `UTRAQUE_CCUSAGE_EXECUTABLE`; it takes precedence over
`UTRAQUE_CCUSAGE_RUNNER` when both are configured. utraque does not download or
update that binary, so its installed version remains under your normal package
management. Update it separately when intended with `brew upgrade ccusage`.

Some installed commands are wrappers with `#!/usr/bin/env node` or launch
other programs. Their absolute path does not help `/usr/bin/env` find those
dependencies. In that case, pass a minimal explicit subprocess path, for
example:

```sh
deploy/install.sh \
  --local-token-file ~/.utraque-token \
  --ccusage-runner bunx \
  --codex-executable codex \
  --path "$HOME/.local/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin"
```

This writes `PATH` into the plist only when `--path` is supplied. Reporting is
restricted to loopback callers, judged by the direct peer address (so a
same-host reverse proxy makes every caller look like loopback). `--local-token-file`
remains recommended; when it is configured, report clients send the same
`X-Utraque-Token` as every other non-health request. Without a configured local
token, loopback report requests need no local-auth header.

`--node localhost` makes launchd bind both `127.0.0.1` and `[::1]`, so it does
not matter which one the client resolves to; utraque serves every descriptor
launchd hands over. Use `--node 127.0.0.1` for IPv4 only. Anything off loopback
— `0.0.0.0` above all — exposes the inference routes to your network. A remote
caller with the shared secret can spend the configured Codex subscription or
DeepSeek balance; Anthropic still requires that caller's own bearer credential.
The provider-report endpoint continues to reject non-loopback callers.

A token over plain HTTP on a LAN protects against unauthenticated spending, not
against someone who can read the traffic: they can read the token and the
caller's Anthropic bearer credential off the wire.

The rule is enforced twice. At startup the binary classifies every listener it is
given by its bound address, and a wildcard, non-loopback or unclassifiable one
without `UTRAQUE_LOCAL_TOKEN` stops startup with a message naming the variable;
with a token it serves and logs one warning. Under launchd a refused start waits
up to a minute before exiting, so a queued connection cannot respawn it in a
tight loop. `install.sh` applies the same rule earlier and more kindly, and
strictly: only `localhost` (any case), `::1` (or its expanded form), or a dotted
quad in `127.0.0.0/8` with no leading zeros count as loopback; any other `--node`
value needs a shared secret and warns even then. An IPv6 literal is accepted in
bare form and bracketed for you where it has to be.

On a loopback listener the browser guard also checks the `Host` header and
accepts only `localhost`, an address in `127.0.0.0/8` and `::1`. A client that
reaches utraque by any other name, even one that resolves to loopback, is
refused: point it at `http://127.0.0.1:PORT` or `http://localhost:PORT`. The
installer's printed base-URL hint says so when `--node` is a DNS name.

## Verify

```sh
launchctl print gui/$(id -u)/com.hughescr.utraque   # launchd's view of the job
curl -fsS http://localhost:8317/healthz | jq        # this request is what starts it
tail -F ~/Library/Logs/utraque/utraque.log          # -F keeps following after a rotation
```

The first `curl` is the interesting one: before it, `launchctl print` shows a job
with no PID, and the port still answers because launchd is holding it. After it,
the job has a PID and the log shows `inherited the listening socket from
launchd`.

With a local token (as in the install commands above), that request returns only
`status`, `version` and `uptime_s`; send the token for the full document:

```sh
curl -fsS -H "X-Utraque-Token: $(< ~/.utraque-token)" http://localhost:8317/healthz | jq
```

To watch the whole cycle, install with `--idle 30s`, make one request, wait, and
watch the process disappear from `launchctl print` while `curl` keeps working.

## Log files and rotation

| File in `~/Library/Logs/utraque/` | What it holds |
|---|---|
| `utraque.log` | The log. The plist names it in `UTRAQUE_LOG_FILE` |
| `utraque.log.0.gz` to `utraque.log.4.gz` | Rotated archives, newest first |
| `utraque.pid` | The process id while utraque runs, empty otherwise. The plist names it in `UTRAQUE_PID_FILE` |
| `utraque.stderr.log` | Panics, errors from before the logger exists (a bad setting, say), and any record that could not be written to `utraque.log` |

newsyslog is macOS's built-in log rotator: launchd runs it as root every hour,
and it follows the rules in `/etc/newsyslog.d/*.conf`. Adding a rule needs root,
so `install.sh` does not do it. It prints a command that writes one line to
`/etc/newsyslog.d/com.hughescr.utraque.conf`; until you run that command the log
is not rotated and keeps growing. For a user `you` the line is:

```
/Users/you/Library/Logs/utraque/utraque.log you:staff 600 5 51200 * BZ /Users/you/Library/Logs/utraque/utraque.pid 29
```

It keeps 5 archives, rotates when an hourly run finds the log at 50 MB or more,
compresses with gzip (`Z`), and adds no marker line of its own to the JSON log
(`B`). After renaming the log, newsyslog sends signal 29 (`SIGINFO`) to the
process in the pid file, and utraque opens the new file; requests in flight are
not disturbed. It is `SIGINFO` and not the usual `SIGHUP` because a crash can
leave a pid in the file that another process later gets: `SIGINFO` is ignored by
default, while `SIGHUP` would kill that process.

When utraque is not running the pid file is empty, so nothing is signalled, and
the next start opens the new file anyway. Do not delete the pid file: newsyslog
leaves the archive uncompressed when it is missing. If utraque cannot open the
new file, it warns and logs to `utraque.stderr.log` until the next rotation
signals it again. launchd holds
`utraque.stderr.log` open and does not reopen it, so do not add a rule for that
one.

Read the archives without unpacking them:

```sh
gzcat ~/Library/Logs/utraque/utraque.log.0.gz | jq .
zgrep '"level":"ERROR"' ~/Library/Logs/utraque/utraque.log.*.gz
```

An agent installed before rotation existed writes its log through launchd, which
would keep writing to the renamed file. To move it over: build the new binary,
re-run `install.sh` with the options you used before, load the new plist (`launchctl bootout`, then
`bootstrap`, or pass `--load`), and only then run the printed `sudo` command. An
existing large `utraque.log` is compressed at the next hourly run.

`uninstall.sh --purge-logs` deletes the whole directory, archives included. If
the newsyslog file exists, `uninstall.sh` prints the `sudo rm` command for it.

## Point Claude Code at it

```sh
export ANTHROPIC_BASE_URL=http://localhost:8317
export CLAUDE_CODE_ENABLE_GATEWAY_MODEL_DISCOVERY=1
```

## Uninstall

```sh
deploy/uninstall.sh --unload
```

Or, by hand:

```sh
launchctl bootout gui/$(id -u)/com.hughescr.utraque
rm ~/Library/LaunchAgents/com.hughescr.utraque.plist
```

Removing the plist alone does not stop a loaded agent — launchd keeps the job,
and the socket, until it is booted out.

## How it works, and what to change if it breaks

**Socket adoption.** Pure Go cannot ask launchd for the inherited descriptors:
`launch_activate_socket(3)` is a C entry point with no syscall equivalent. So
`internal/launchd` carries a darwin-only cgo shim that calls it, converts each
descriptor with `net.FileListener`, and serves them all. One `Sockets` entry can
produce several descriptors (one per address family), which is why utraque
accepts a set of listeners rather than one.

**Fallback.** When `launch_activate_socket` reports `ESRCH` ("not managed by
launchd") or `ENOENT` ("no socket by that name") — the normal answers for a
manual start — utraque binds `UTRAQUE_LISTEN` itself and logs why. `go run
./cmd/utraque` therefore behaves exactly as it did before socket activation
existed, and so does a `CGO_ENABLED=0` build, which cannot make the call at all.
Any *other* failure is fatal rather than falling back: if launchd really does
hold the socket, binding the same address ourselves would only collide with it.

**Idle exit and streaming.** The idle timer is held open for the whole of every
request, so a streamed answer that says nothing for an hour cannot trigger an
exit mid-stream. When the timer does fire it cancels the serving context, which
stops accepting and then waits up to 25 seconds for in-flight responses to
finish. `ExitTimeOut` in the plist is 30 seconds so launchd cannot `SIGKILL`
through that drain.

**Idle default.** utraque only defaults to a 1h self-exit when launchd handed it
the socket. Started by hand it defaults to never exiting, because there would be
nothing to bring it back. `UTRAQUE_IDLE_TIMEOUT` overrides both directions;
`0` means never.

**Re-activation latency.** `ThrottleInterval` is 1 second. launchd's 10-second
default would stall the first request after an idle exit behind the throttle.

### Common problems

| Symptom | Cause |
|---|---|
| `Bootstrap failed: 5: Input/output error` | A copy is already loaded — `launchctl bootout` first |
| Port answers, nothing ever starts | `Sockets` key name and `UTRAQUE_LAUNCHD_SOCKET` disagree |
| `launchd: this process holds no socket by that name` in the log | Same disagreement, seen from utraque's side; it fell back to its own bind |
| Job respawns constantly | utraque is exiting at startup — read `utraque.stderr.log`, then `utraque.log`; `launchctl print` shows the last exit status |
| Log says `refusing socket activation; delaying exit for one minute` with `listener refused: configure UTRAQUE_LOCAL_TOKEN or bind only to loopback` | The `Sockets` entry binds a non-loopback address and no token is set (`install.sh` normally refuses this; a hand-edited plist can bypass it). Set `UTRAQUE_LOCAL_TOKEN`, or bind loopback |
| `403 permission_error` with `requests with Origin…` or `unrecognised Host…` | The browser guard. A browser sent the request, or the client used a `Host` other than `localhost`, a `127.0.0.0/8` address or `::1`; use `http://127.0.0.1:PORT` or `http://localhost:PORT` as the base URL |
| Requests fail after a code change | launchd runs the path recorded in the plist; rebuild in place or re-run `install.sh` |
