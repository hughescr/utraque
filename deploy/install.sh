#!/usr/bin/env bash
#
# install.sh — write utraque's launchd agent plist.
#
# It renders deploy/com.hughescr.utraque.plist.template into
# ~/Library/LaunchAgents/com.hughescr.utraque.plist and stops. It prints every
# file it touches and every launchctl command you will want, but it does NOT
# run launchctl unless you pass --load: loading an agent changes what is running
# on your machine, and that stays your decision.
#
# It also prints the sudo command that has macOS's newsyslog rotate the log, or
# says that this is already set up. It never runs sudo itself.
#
# Idempotent: re-running with the same options reports "unchanged" and rewrites
# nothing.
#
# Usage: deploy/install.sh [options]
#   --binary PATH        utraque binary to run (default: ./bin/utraque, then $PATH)
#   --port PORT          port launchd binds (default: 8317)
#   --node HOST          address launchd binds (default: localhost, both loopback families)
#   --idle DURATION      idle self-exit, Go duration; 0 never exits (default: 1h)
#   --local-token TOKEN  UTRAQUE_LOCAL_TOKEN shared secret for the loopback port
#                        (visible in ps while this script runs; prefer the file
#                        or environment forms below)
#   --local-token-file F read the shared secret from F, or from stdin for '-'
#                        (also read from $UTRAQUE_LOCAL_TOKEN if neither is given)
#   --codex-home PATH    CODEX_HOME to write into the plist. launchd does NOT
#                        inherit your shell's CODEX_HOME, so pass this if you
#                        keep Codex somewhere other than ~/.codex -- otherwise
#                        the agent reads ~/.codex/auth.json and reports a
#                        missing credential (default: omitted)
#   --deepseek-api-key-file PATH
#                        write this path as UTRAQUE_DEEPSEEK_API_KEY_FILE. The
#                        key file is never read or copied by this installer
#   --ccusage-runner PATH resolve and write UTRAQUE_CCUSAGE_RUNNER (the
#                        application default is bunx)
#   --ccusage-executable PATH
#                        resolve and write UTRAQUE_CCUSAGE_EXECUTABLE for a
#                        native ccusage binary; this takes precedence over bunx
#   --codex-executable PATH
#                        resolve and write UTRAQUE_CODEX_EXECUTABLE (the
#                        application default is codex)
#   --path PATH          PATH for launchd-started subprocesses (default: omitted)
#   --log-level LEVEL    debug|info|warn|error (default: info)
#   --log-format FORMAT  json|text (default: json)
#   --load               after writing, run the launchctl bootstrap for you
#   --force              rewrite the plist even when it is already identical
#   --check-node HOST    exit 0 if HOST is a loopback address, 1 if not; touches
#                        nothing else (the regression test uses this)
#   -h, --help           this text

set -euo pipefail

LABEL="com.hughescr.utraque"
SOCKET_NAME="Listener"

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd -- "$here/.." && pwd)
template="$here/$LABEL.plist.template"

agents_dir="$HOME/Library/LaunchAgents"
plist="$agents_dir/$LABEL.plist"
log_dir="$HOME/Library/Logs/utraque"
log_file="$log_dir/utraque.log"
pid_file="$log_dir/utraque.pid"
# launchd keeps stdout and stderr open, so they get a file that is not rotated.
stderr_path="$log_dir/utraque.stderr.log"
# Only read, never written, by this script. The regression test overrides the
# directory so that it does not depend on what this machine has installed.
newsyslog_conf="${UTRAQUE_NEWSYSLOG_DIR:-/etc/newsyslog.d}/$LABEL.conf"

binary=""
port="8317"
node="localhost"
idle="1h"
local_token=""
local_token_file=""
codex_home=""
deepseek_api_key_file=""
ccusage_runner=""
ccusage_executable=""
codex_executable=""
service_path=""
log_level="info"
log_format="json"
do_load=0
force=0

die() { printf 'install.sh: %s\n' "$*" >&2; exit 1; }
say() { printf '%s\n' "$*"; }
# shell_quote TEXT: TEXT as one single-quoted word, for the commands printed.
shell_quote() { printf "'%s'" "$(printf '%s' "$1" | sed "s/'/'\\\\''/g")"; }

usage() { sed -n '2,/^set -euo/{/^set -euo/d;s/^#//;s/^ //;p;}' "${BASH_SOURCE[0]}"; }

# is_loopback_node HOST succeeds only for an address that cannot leave this
# machine: a dotted quad 127.a.b.c with every octet 0-255 (no leading zeros,
# which some resolvers read as octal), ::1 or its expanded spelling, or
# localhost in any case. It is literal on purpose: '127.example.net' and
# '127.0.0.1.example' are DNS names that can resolve anywhere, so they are
# not loopback, and nothing here resolves names. It sits above the option loop
# so --check-node can use it before the installer does anything else.
is_loopback_node() {
	local host octet_re quad_re i
	# The sentinel dot keeps command substitution from stripping a trailing
	# newline, which would turn '127.0.0.1<newline>' into a loopback address.
	host=$(printf '%s.' "$1" | tr '[:upper:]' '[:lower:]')
	host=${host%.}
	case "$host" in
		localhost|::1|0:0:0:0:0:0:0:1) return 0 ;;
	esac
	octet_re='(0|[1-9][0-9]?|[1-9][0-9][0-9])'
	quad_re="^127\\.$octet_re\\.$octet_re\\.$octet_re\$"
	[[ $host =~ $quad_re ]] || return 1
	for i in 1 2 3; do
		[ "${BASH_REMATCH[$i]}" -le 255 ] || return 1
	done
	return 0
}

while [ $# -gt 0 ]; do
	case "$1" in
		--binary)      binary="${2:-}"; shift 2 ;;
		--port)        port="${2:-}"; shift 2 ;;
		--node)        node="${2:-}"; shift 2 ;;
		--idle)        idle="${2:-}"; shift 2 ;;
		--local-token) local_token="${2:-}"; shift 2 ;;
		--local-token-file) local_token_file="${2:-}"; shift 2 ;;
		--codex-home)  codex_home="${2:-}"; shift 2 ;;
		--deepseek-api-key-file)
			if [ $# -lt 2 ] || [ -z "$2" ]; then die "--deepseek-api-key-file requires a path"; fi
			deepseek_api_key_file="$2"; shift 2 ;;
		--ccusage-runner)
			if [ $# -lt 2 ] || [ -z "$2" ]; then die "--ccusage-runner requires a path or command name"; fi
			ccusage_runner="$2"; shift 2 ;;
		--ccusage-executable)
			if [ $# -lt 2 ] || [ -z "$2" ]; then die "--ccusage-executable requires a path or command name"; fi
			ccusage_executable="$2"; shift 2 ;;
		--codex-executable)
			if [ $# -lt 2 ] || [ -z "$2" ]; then die "--codex-executable requires a path or command name"; fi
			codex_executable="$2"; shift 2 ;;
		--path)
			if [ $# -lt 2 ] || [ -z "$2" ]; then die "--path requires a value"; fi
			service_path="$2"; shift 2 ;;
		--log-level)   log_level="${2:-}"; shift 2 ;;
		--log-format)  log_format="${2:-}"; shift 2 ;;
		--load)        do_load=1; shift ;;
		--force)       force=1; shift ;;
		--check-node)
			[ $# -ge 2 ] || die "--check-node requires a value"
			if is_loopback_node "$2"; then exit 0; fi
			exit 1 ;;
		-h|--help)     usage; exit 0 ;;
		*)             die "unknown option $1 (try --help)" ;;
	esac
done

[ -f "$template" ] || die "template not found: $template"

expand_home_path() {
	case "$1" in
		\~/*) printf '%s/%s\n' "$HOME" "${1:2}" ;;
		*)   printf '%s\n' "$1" ;;
	esac
}

absolute_path() {
	local value dir base
	value=$(expand_home_path "$1")
	case "$value" in
		/*) ;;
		*) value="$PWD/$value" ;;
	esac
	dir=$(dirname -- "$value")
	base=$(basename -- "$value")
	[ -d "$dir" ] || die "directory does not exist for $2: $dir"
	dir=$(cd -- "$dir" && pwd)
	printf '%s/%s\n' "$dir" "$base"
}

resolve_executable() {
	local value resolved
	value=$(expand_home_path "$1")
	[ -n "$value" ] || die "$2 must not be empty"
	case "$value" in
		*/*) resolved=$(absolute_path "$value" "$2") ;;
		*)
			resolved=$(command -v "$value" 2>/dev/null) || die "cannot find $2 executable: $value"
			resolved=$(absolute_path "$resolved" "$2") ;;
	esac
	if [ ! -f "$resolved" ] || [ ! -x "$resolved" ]; then die "not an executable file for $2: $resolved"; fi
	printf '%s\n' "$resolved"
}

# Resolve the binary: an explicit path, then the repo build, then $PATH.
if [ -z "$binary" ]; then
	if [ -x "$repo/bin/utraque" ]; then
		binary="$repo/bin/utraque"
	elif command -v utraque >/dev/null 2>&1; then
		binary=$(command -v utraque)
	elif command -v go >/dev/null 2>&1 && [ -x "$(go env GOBIN 2>/dev/null)/utraque" ]; then
		# `go install ./cmd/utraque` lands here, and this directory is often not
		# on PATH on a fresh Go setup, so command -v above would miss it.
		binary="$(go env GOBIN)/utraque"
	elif command -v go >/dev/null 2>&1 && [ -x "$(go env GOPATH 2>/dev/null)/bin/utraque" ]; then
		binary="$(go env GOPATH)/bin/utraque"
	else
		die "no utraque binary found. Build one with 'go build -o bin/utraque ./cmd/utraque', or install one with 'go install ./cmd/utraque', or pass --binary PATH."
	fi
fi
case "$binary" in
	/*) ;;
	*)  binary="$(cd -- "$(dirname -- "$binary")" && pwd)/$(basename -- "$binary")" ;;
esac
[ -x "$binary" ] || die "not an executable file: $binary"

if [ -n "$deepseek_api_key_file" ]; then
	deepseek_api_key_file=$(absolute_path "$deepseek_api_key_file" "--deepseek-api-key-file")
	[ -f "$deepseek_api_key_file" ] || die "not a file for --deepseek-api-key-file: $deepseek_api_key_file"
	[ -r "$deepseek_api_key_file" ] || die "cannot read --deepseek-api-key-file: $deepseek_api_key_file"
fi
if [ -n "$ccusage_runner" ]; then
	ccusage_runner=$(resolve_executable "$ccusage_runner" "--ccusage-runner")
fi
if [ -n "$ccusage_executable" ]; then
	ccusage_executable=$(resolve_executable "$ccusage_executable" "--ccusage-executable")
fi
if [ -n "$codex_executable" ]; then
	codex_executable=$(resolve_executable "$codex_executable" "--codex-executable")
fi
if [ -n "$service_path" ] && [[ "$service_path" == *$'\n'* ]]; then
	die "--path must not contain a newline"
fi

# Every rendered value is validated HERE. utraque validates its own
# configuration before it reaches launchd's socket, so a value launchd accepts
# but utraque rejects makes the daemon exit 1 on every activation — and with
# ThrottleInterval 1 in the template, that is a respawn loop once a second.
# Stopping now is much easier to debug than reading launchd's log to find out.
case "$port" in
	''|*[!0-9]*) die "--port must be a number, got '$port'" ;;
esac
if [ "$port" -lt 1 ] || [ "$port" -gt 65535 ]; then
	die "--port must be between 1 and 65535, got '$port'"
fi

[ -n "$node" ] || die "--node must not be empty"
case "$node" in
	*[!A-Za-z0-9.:_-]*) die "--node must be a hostname or an IP literal, got '$node'" ;;
esac

# UTRAQUE_LISTEN is parsed with net.SplitHostPort, so an IPv6 literal has to be
# bracketed. Without this, '--node ::1' renders '::1:8317', which utraque
# rejects at startup — the respawn loop above, from an address that is fine.
# SockNodeName in the plist takes the bare form, so only the env var changes.
case "$node" in
	*:*) listen="[$node]:$port" ;;
	*)   listen="$node:$port" ;;
esac

# A Go duration, which is what config.LoadFrom parses. '0' means never exit.
if ! grep -Eq '^(0|([0-9]+(\.[0-9]+)?(ns|us|ms|s|m|h))+)$' <<<"$idle"; then
	die "--idle must be a Go duration such as 90s, 1h or 1h30m (or 0 to never self-exit), got '$idle'"
fi

case "$log_level" in
	debug|info|warn|error) ;;
	*) die "--log-level must be debug|info|warn|error, got '$log_level'" ;;
esac
case "$log_format" in
	json|text) ;;
	*) die "--log-format must be json|text, got '$log_format'" ;;
esac

# The shared secret, in decreasing order of how much of it ends up in `ps` and
# in your shell history: a file (or stdin), the environment, then argv.
if [ -n "$local_token_file" ]; then
	[ -z "$local_token" ] || die "pass --local-token or --local-token-file, not both"
	if [ "$local_token_file" = "-" ]; then
		local_token=$(cat)
	else
		[ -r "$local_token_file" ] || die "cannot read --local-token-file: $local_token_file"
		local_token=$(cat -- "$local_token_file")
	fi
	local_token=${local_token%%$'\n'*}
	[ -n "$local_token" ] || die "--local-token-file gave an empty token"
elif [ -z "$local_token" ] && [ -n "${UTRAQUE_LOCAL_TOKEN:-}" ]; then
	local_token="$UTRAQUE_LOCAL_TOKEN"
fi

# Binding off loopback publishes both subscriptions to the network. With no
# shared secret that is unauthenticated spending by anything that can route to
# this machine, so it is refused rather than warned about. A token makes it a
# deliberate choice, which is the user's to make.
if ! is_loopback_node "$node"; then
	[ -n "$local_token" ] || die "--node '$node' is not loopback, so the port would be reachable from your network with no authentication at all. Pass a shared secret too (--local-token-file, or \$UTRAQUE_LOCAL_TOKEN), or bind loopback (127.0.0.1, ::1 or localhost)."
	say "WARNING: --node '$node' is not loopback. Both subscriptions will be reachable from your network, gated only by the shared secret."
fi

# launchd re-executes the recorded path, so a binary inside a build directory
# that gets cleaned leaves the agent broken until the next install.
case "$binary" in
	*/bin/utraque)
		say "note: the agent will run $binary — reinstall if you move or clean that path" ;;
esac

xml_escape() {
	printf '%s' "$1" | sed -e 's/&/\&amp;/g' -e 's/</\&lt;/g' -e 's/>/\&gt;/g'
}

# Optional entries appended to EnvironmentVariables, tab-indented to match.
extra_env=""
add_env() {
	extra_env="$extra_env		<key>$1</key>
		<string>$(xml_escape "$2")</string>
"
}
if [ -n "$local_token" ]; then add_env "UTRAQUE_LOCAL_TOKEN" "$local_token"; fi
if [ -n "$codex_home" ]; then add_env "CODEX_HOME" "$codex_home"; fi
if [ -n "$deepseek_api_key_file" ]; then add_env "UTRAQUE_DEEPSEEK_API_KEY_FILE" "$deepseek_api_key_file"; fi
if [ -n "$ccusage_runner" ]; then add_env "UTRAQUE_CCUSAGE_RUNNER" "$ccusage_runner"; fi
if [ -n "$ccusage_executable" ]; then add_env "UTRAQUE_CCUSAGE_EXECUTABLE" "$ccusage_executable"; fi
if [ -n "$codex_executable" ]; then add_env "UTRAQUE_CODEX_EXECUTABLE" "$codex_executable"; fi
if [ -n "$service_path" ]; then add_env "PATH" "$service_path"; fi

template_text=$(cat "$template")
rendered="$template_text"
substitute() {
	rendered="${rendered//@$1@/$2}"
}
substitute LABEL             "$(xml_escape "$LABEL")"
substitute PROGRAM           "$(xml_escape "$binary")"
substitute SOCKET_NAME       "$(xml_escape "$SOCKET_NAME")"
substitute SOCK_NODE         "$(xml_escape "$node")"
substitute SOCK_PORT         "$(xml_escape "$port")"
substitute LISTEN            "$(xml_escape "$listen")"
substitute IDLE_TIMEOUT      "$(xml_escape "$idle")"
substitute LOG_LEVEL         "$(xml_escape "$log_level")"
substitute LOG_FORMAT        "$(xml_escape "$log_format")"
substitute LOG_FILE          "$(xml_escape "$log_file")"
substitute PID_FILE          "$(xml_escape "$pid_file")"
substitute STDOUT            "$(xml_escape "$stderr_path")"
substitute STDERR            "$(xml_escape "$stderr_path")"
substitute EXTRA_ENVIRONMENT "$extra_env"

say "utraque launchd agent"
say "  label      $LABEL"
say "  binary     $binary"
say "  socket     $SOCKET_NAME -> $listen (launchd binds it; utraque adopts it)"
say "  idle exit  $idle"
say "  log        $log_file"
say "  stderr     $stderr_path (panics and startup errors only)"
if [ -n "$local_token" ]; then
	say "  local auth UTRAQUE_LOCAL_TOKEN is set (the plist is written mode 600)"
else
	say "  local auth none — any local process can spend both subscriptions through this port"
fi
if [ -n "$deepseek_api_key_file" ]; then
	say "  DeepSeek key file $deepseek_api_key_file (path only; key was not read)"
fi
if [ -n "$ccusage_runner" ]; then say "  ccusage runner $ccusage_runner"; fi
if [ -n "$ccusage_executable" ]; then say "  native ccusage executable $ccusage_executable (takes precedence)"; fi
if [ -n "$codex_executable" ]; then say "  Codex executable $codex_executable"; fi
if [ -n "$service_path" ]; then say "  subprocess PATH is explicitly set"; fi
say ""

# Validate before touching anything installed: a malformed plist that launchd
# refuses is much harder to debug than a script that stops here.
tmp=$(mktemp "${TMPDIR:-/tmp}/utraque-plist.XXXXXX")
chmod 600 "$tmp"
backup=""
staged=""
cleanup() { rm -f "$tmp" ${staged:+"$staged"} ${backup:+"$backup"}; }
trap cleanup EXIT
printf '%s\n' "$rendered" > "$tmp"
if ! plutil -lint "$tmp" >/dev/null; then
	die "the rendered plist is not valid; nothing was installed"
fi

mkdir -p "$agents_dir"
say "ensured  $agents_dir"
mkdir -p "$log_dir"
say "ensured  $log_dir"
# newsyslog compresses the archive when this file is empty, but not when it is
# missing, so a rotation before utraque first starts needs it to exist.
if [ -e "$pid_file" ]; then
	say "kept     $pid_file"
else
	(umask 077; : > "$pid_file")
	say "created  $pid_file (empty until utraque runs)"
fi

if [ -f "$plist" ] && [ "$force" -eq 0 ] && cmp -s "$tmp" "$plist"; then
	# Re-assert the mode even when the contents are identical: the file may hold
	# UTRAQUE_LOCAL_TOKEN and something else may have loosened it since.
	chmod 600 "$plist"
	say "unchanged $plist (mode 600)"
else
	action="wrote"
	if [ -f "$plist" ]; then
		action="updated"
		# Kept only so --load can put the working agent back if the new plist
		# fails to bootstrap. Removed by the EXIT trap either way.
		backup=$(mktemp "${TMPDIR:-/tmp}/utraque-plist-prev.XXXXXX")
		chmod 600 "$backup"
		cat "$plist" > "$backup"
	fi
	# Stage inside the target directory and rename over the destination: the
	# rename is atomic, it cannot be redirected by a symlink sitting at $plist,
	# and the mode is right BEFORE any content exists rather than a chmod later
	# — which, with a token in the file, was a world-readable window.
	staged=$(mktemp "$agents_dir/.$LABEL.plist.XXXXXX")
	chmod 600 "$staged"
	cat "$tmp" > "$staged"
	mv -f "$staged" "$plist"
	staged=""
	say "$action  $plist (mode 600)"
fi
say ""

domain="gui/$(id -u)"
if [ "$do_load" -eq 1 ]; then
	say "loading the agent (--load was given)"
	booted_out=0
	if launchctl print "$domain/$LABEL" >/dev/null 2>&1; then
		say "+ launchctl bootout $domain/$LABEL"
		launchctl bootout "$domain/$LABEL" || true
		booted_out=1
	fi
	say "+ launchctl bootstrap $domain $plist"
	if ! launchctl bootstrap "$domain" "$plist"; then
		# The bootout above already stopped whatever was working. Put it back
		# rather than leaving the machine with no agent at all.
		if [ -n "$backup" ] && [ -f "$backup" ]; then
			say "bootstrap failed; restoring the previous plist and reloading it"
			cat "$backup" > "$plist"
			chmod 600 "$plist"
			if launchctl bootstrap "$domain" "$plist"; then
				say "the previous agent is loaded again; the new plist was not installed"
			else
				say "the previous agent could not be reloaded either — NOTHING is loaded now"
			fi
		elif [ "$booted_out" -eq 1 ]; then
			# No backup exists because the plist on disk was already identical --
			# but an agent WAS running and the bootout above stopped it. The
			# installed plist is still the right one, so just load it again.
			say "bootstrap failed; the plist was unchanged, so reloading it as-is"
			if launchctl bootstrap "$domain" "$plist"; then
				say "the previous agent is loaded again"
			else
				say "the previous agent could not be reloaded either -- NOTHING is loaded now"
			fi
		else
			say "nothing was loaded before this, so nothing was rolled back"
		fi
		die "launchctl bootstrap failed"
	fi
	say ""
	say "loaded. launchd now holds $listen; the first request starts utraque."
else
	say "Nothing has been loaded. To start it, run:"
	say ""
	say "    launchctl bootstrap $domain $plist"
	say ""
	say "If a previous version is already loaded, bootout first:"
	say ""
	say "    launchctl bootout $domain/$LABEL"
	say "    launchctl bootstrap $domain $plist"
fi
say ""

# newsyslog splits its fields on whitespace, starts a comment at '#' and treats
# '\' as an escape.
# Names it could not parse as owner:group are given as numbers instead.
owner="$(id -un):$(id -gn)"
case "$owner" in
	*[!A-Za-z0-9._:-]*) owner="$(id -u):$(id -g)" ;;
esac
# Five archives, rotated above 51200 KB, at any hour (*). B: no marker line,
# which would not be JSON. Z: gzip. Then the pid file, and the signal to send to
# the process it names: 29 is SIGINFO, which utraque reopens its log on and any
# other process that has inherited a stale pid ignores by default.
newsyslog_entry="$log_file $owner 600 5 51200 * BZ $pid_file 29"
case "$log_file$pid_file" in
	*[[:space:]]*|*'#'*|*\\*)
		say "Log rotation cannot be configured: newsyslog.conf cannot hold a path under"
		say "$log_dir (whitespace, '#' or a backslash), so the log will keep growing." ;;
	*)
		if [ -f "$newsyslog_conf" ] && printf '%s\n' "$newsyslog_entry" | cmp -s - "$newsyslog_conf"; then
			say "Log rotation is already set up in $newsyslog_conf; nothing to do."
		else
			if [ -e "$newsyslog_conf" ]; then
				say "Log rotation: $newsyslog_conf exists but differs from this install."
			else
				say "Log rotation is not set up yet."
			fi
			say "First load this plist (above), so that the agent runs this binary with it: an"
			say "older one does not reopen its log. Only then run this, which has macOS's"
			say "newsyslog rotate the log above 50 MB, keeping 5 compressed archives:"
			say ""
			say "    printf '%s\\n' $(shell_quote "$newsyslog_entry") | sudo tee $(shell_quote "$newsyslog_conf") >/dev/null"
		fi ;;
esac
say ""
say "Then, to confirm it works:"
say ""
say "    launchctl print $domain/$LABEL      # launchd's view of the job"
say "    curl -s http://$listen/healthz      # first request; this is what starts utraque"
say "    tail -F $(shell_quote "$log_file")"
say ""
say "Point Claude Code at it with:  ANTHROPIC_BASE_URL=http://$listen"
# A DNS name (not an IP literal, which is judged by the bind address alone) may
# resolve to loopback, where utraque refuses every Host except localhost and
# loopback literals. Nothing here resolves it, so say what to do if it does.
case "$node" in
	*:*) ;;
	*[!0-9.]*)
		if ! is_loopback_node "$node"; then
			say "If '$node' resolves to this machine's loopback address, use http://127.0.0.1:$port (or http://localhost:$port) in that URL and in the curl above instead: utraque refuses other Host names on a loopback listener."
		fi ;;
esac
say "Uninstall with:               $here/uninstall.sh"
