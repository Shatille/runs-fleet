#!/bin/bash
# Post-bake smoke test. Runs inside the Packer builder after provision-runs-fleet.sh
# and before the AMI snapshot, so a defective AMI fails the build instead of being
# promoted to the launch template default. Cheapest checks only — anything that
# requires AWS/Vault/GitHub credentials belongs in an integration test.
set -euo pipefail

ARCH=$(uname -m)
case "$ARCH" in
  x86_64)  EXPECTED_ELF="x86-64" ;;
  aarch64) EXPECTED_ELF="aarch64" ;;
  *) echo "FAIL: unsupported arch: $ARCH" >&2; exit 1 ;;
esac

fail() { echo "FAIL: $*" >&2; exit 1; }

# newest_toolcache_dir <tool> <minor> — echo the highest-versioned tool-cache dir
# matching <tool>/<minor>.*/<platform> (empty if none). Uses shell globbing, not
# ls-parsing, and picks the highest patch deterministically when several exist.
newest_toolcache_dir() {
  local tool="$1" minor="$2" best="" d
  for d in "/opt/hostedtoolcache/${tool}/${minor}."*"/${TOOLCACHE_PLATFORM}"; do
    [ -d "$d" ] || continue
    if [ -z "$best" ]; then
      best="$d"
    else
      best=$(printf '%s\n%s\n' "$best" "$d" | sort -V | tail -n1)
    fi
  done
  printf '%s' "$best"
}

echo "==> Validating agent binary"
AGENT=/opt/runs-fleet/runs-fleet-agent
[ -x "$AGENT" ] || fail "$AGENT missing or not executable"
file "$AGENT" | grep -q "ELF" || fail "$AGENT is not an ELF binary: $(file -b "$AGENT")"
# Catches the most common silent-failure mode: docker pull --platform falling
# back to the host arch when the requested platform is missing from :latest.
file "$AGENT" | grep -q "$EXPECTED_ELF" \
  || fail "$AGENT arch mismatch (expected $EXPECTED_ELF): $(file -b "$AGENT")"
# Loader sanity: exec the binary briefly. We don't care about exit code (it'll
# fail on missing config), only that the kernel can load it. A wrong-arch binary
# that `file` somehow misidentified will surface here as "exec format error".
set +e
out=$(sudo timeout 1 "$AGENT" 2>&1)
set -e
echo "$out" | grep -qi "exec format error" \
  && fail "agent binary cannot be exec'd on $ARCH: $out"
echo "  OK: $(file -b "$AGENT")"

echo "==> Validating boot helper library"
LIB=/opt/runs-fleet/boot-lib.sh
[ -s "$LIB" ] || fail "$LIB missing or empty"
bash -n "$LIB" || fail "$LIB has a shell syntax error"
echo "  OK: $LIB"

echo "==> Validating bootstrap script"
BOOT=/opt/runs-fleet/agent-bootstrap.sh
[ -x "$BOOT" ] || fail "$BOOT missing or not executable"
[ -s "$BOOT" ] || fail "$BOOT is empty"
bash -n "$BOOT" || fail "$BOOT has a shell syntax error"
echo "  OK: $BOOT"

echo "==> Validating cloud-init per-boot script"
PERBOOT=/var/lib/cloud/scripts/per-boot/runs-fleet-bootstrap.sh
[ -x "$PERBOOT" ] || fail "$PERBOOT missing or not executable"
bash -n "$PERBOOT" || fail "$PERBOOT has a shell syntax error"
echo "  OK: $PERBOOT"

echo "==> Validating systemd unit"
UNIT=/etc/systemd/system/runs-fleet-agent.service
[ -f "$UNIT" ] || fail "$UNIT missing"
# systemd-analyze verify catches typos in [Unit]/[Service]/[Install] keys,
# bad ExecStart paths, broken After=/Requires= references, etc.
sudo systemd-analyze verify "$UNIT" || fail "$UNIT failed systemd verification"
# The unit must point the runner at the pre-populated tool cache, or
# actions/setup-python falls back to a download that 404s on AL2023.
grep -qF "AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache" "$UNIT" \
  || fail "$UNIT missing AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache"
# The unit must set pipx's bin dir and put it on the job PATH, or `pipx install`
# launchers (poetry, …) aren't found by later steps.
grep -qF "PIPX_BIN_DIR=/opt/pipx/bin" "$UNIT" \
  || fail "$UNIT missing PIPX_BIN_DIR=/opt/pipx/bin"
grep -qE "^Environment=PATH=/opt/pipx/bin:" "$UNIT" \
  || fail "$UNIT PATH does not prepend /opt/pipx/bin"
# Without this, actions/setup-dotnet installs to root-owned /usr/share/dotnet and the
# job fails on mkdir; it reads no other override.
grep -qF "DOTNET_INSTALL_DIR=/opt/dotnet" "$UNIT" \
  || fail "$UNIT missing DOTNET_INSTALL_DIR=/opt/dotnet"
echo "  OK: $UNIT"

echo "==> Validating pipx bin dir"
[ -d /opt/pipx/bin ] || fail "/opt/pipx/bin missing"
# ec2-user runs `pipx install` during the job, so the dir must be writable by it.
sudo -u ec2-user test -w /opt/pipx/bin || fail "/opt/pipx/bin not writable by ec2-user"
echo "  OK: /opt/pipx/bin (ec2-user-writable)"

echo "==> Validating .NET install dir"
[ -d /opt/dotnet ] || fail "/opt/dotnet missing"
# actions/setup-dotnet unpacks the SDK here as ec2-user during the job.
sudo -u ec2-user test -w /opt/dotnet || fail "/opt/dotnet not writable by ec2-user"
echo "  OK: /opt/dotnet (ec2-user-writable)"

echo "==> Validating Python toolchain"
case "$ARCH" in
  x86_64)  TOOLCACHE_PLATFORM="x64" ;;
  aarch64) TOOLCACHE_PLATFORM="arm64" ;;
esac
# Unversioned python/pip must resolve (jobs were hitting "command not found") and
# default to 3.12; pipx must be usable.
command -v python >/dev/null || fail "python not on PATH"
command -v pip >/dev/null || fail "pip not on PATH"
command -v pipx >/dev/null || fail "pipx not on PATH"
PYVER=$(python --version 2>&1)
case "$PYVER" in
  "Python 3.12."*) : ;;
  *) fail "python default is not 3.12: $PYVER" ;;
esac
# Each baked version must be installed and present in the tool cache with its
# .complete marker and a runnable interpreter, so actions/setup-python resolves it
# offline instead of downloading.
for v in 3.11 3.12 3.13; do
  command -v "python${v}" >/dev/null || fail "python${v} not installed"
  entry=$(newest_toolcache_dir Python "$v")
  [ -n "$entry" ] || fail "no tool-cache entry for Python ${v} (${TOOLCACHE_PLATFORM})"
  [ -f "${entry}.complete" ] || fail "missing ${TOOLCACHE_PLATFORM}.complete for Python ${v}"
  "${entry}/bin/python" --version >/dev/null 2>&1 || fail "tool-cache Python ${v} interpreter not runnable"
done
echo "  OK: python=$PYVER; pipx=$(pipx --version 2>&1); tool cache 3.11/3.12/3.13 ($TOOLCACHE_PLATFORM)"

echo "==> Validating Ruby toolchain"
# Unversioned ruby/gem/bundle must resolve (default 3.4).
command -v ruby >/dev/null || fail "ruby not on PATH"
command -v gem >/dev/null || fail "gem not on PATH"
command -v bundle >/dev/null || fail "bundle not on PATH"
RBVER=$(ruby -e 'print RUBY_VERSION')
case "$RBVER" in
  3.4.*) : ;;
  *) fail "ruby default is not 3.4: $RBVER" ;;
esac
# Each baked version present in the tool cache with its .complete marker and a
# runnable interpreter, so ruby/setup-ruby resolves it offline instead of downloading.
for v in 3.2 3.4; do
  command -v "ruby${v}" >/dev/null || fail "ruby${v} not installed"
  entry=$(newest_toolcache_dir Ruby "$v")
  [ -n "$entry" ] || fail "no tool-cache entry for Ruby ${v} (${TOOLCACHE_PLATFORM})"
  [ -f "${entry}.complete" ] || fail "missing ${TOOLCACHE_PLATFORM}.complete for Ruby ${v}"
  "${entry}/bin/ruby" --version >/dev/null 2>&1 || fail "tool-cache Ruby ${v} interpreter not runnable"
done
echo "  OK: ruby=$RBVER; tool cache 3.2/3.4 ($TOOLCACHE_PLATFORM)"

echo "==> Validating native-build headers"
# -devel packages must ship the headers, or jobs compiling C extensions / native gems
# fail (gcc alone isn't enough).
for v in 3.11 3.12 3.13; do
  [ -f "/usr/include/python${v}/Python.h" ] \
    || fail "Python.h missing for python${v} (python${v}-devel not installed?)"
done
# Only the default Ruby has -devel: ruby<ver>-devel packages conflict on AL2023
# (shared unversioned headers), so headers exist for `ruby` (3.4) only.
ruby -e 'require "rbconfig"; exit(File.exist?(File.join(RbConfig::CONFIG["rubyhdrdir"], "ruby.h")) ? 0 : 1)' \
  || fail "ruby.h missing for the default ruby (ruby-devel not installed?)"
echo "  OK: Python (per-version) + default-Ruby dev headers present"

echo "==> Validating pre-baked Node/Go/Java tool cache"
# <tool> <version-prefix> <relative-bin> <version-arg...>: assert a runnable entry with
# a .complete marker exists, so setup-node/go/java resolve it offline.
check_toolcache() {
  local tool="$1" prefix="$2" relbin="$3"; shift 3
  local entry
  entry=$(newest_toolcache_dir "$tool" "$prefix")
  [ -n "$entry" ] || fail "no tool-cache entry for ${tool} ${prefix} (${TOOLCACHE_PLATFORM})"
  [ -f "${entry}.complete" ] || fail "missing ${TOOLCACHE_PLATFORM}.complete for ${tool} ${prefix}"
  "${entry}/${relbin}" "$@" >/dev/null 2>&1 || fail "${tool} ${prefix} (${relbin}) not runnable"
}
for m in 20 22 24 20.12 22.15 22.18; do check_toolcache node "$m" bin/node --version; done
for m in 1.24 1.25 1.26; do check_toolcache go "$m" bin/go version; done
# Consumer go.mod files pin exact patches, which setup-go passes through as explicit
# specs that bypass range matching, so each pinned patch needs its own entry present
# and runnable — a prefix match on the line would pass even if the patch were absent.
for v in 1.25.0 1.25.1 1.25.2 1.25.4 1.25.5 1.25.7 1.25.8 1.25.12; do
  [ -x "/opt/hostedtoolcache/go/${v}/${TOOLCACHE_PLATFORM}/bin/go" ] \
    || fail "no runnable tool-cache entry for pinned go ${v} (${TOOLCACHE_PLATFORM})"
  [ -f "/opt/hostedtoolcache/go/${v}/${TOOLCACHE_PLATFORM}.complete" ] \
    || fail "missing ${TOOLCACHE_PLATFORM}.complete for pinned go ${v}"
done
for m in 17 21; do check_toolcache Java_Temurin-Hotspot_jdk "$m" bin/java --version; done
command -v go >/dev/null || fail "go not on PATH"
echo "  OK: tool cache node 20/22/24 (+20.12, 22.15, 22.18), go 1.24/1.25/1.26 (+8 pinned patches), Temurin 17/21 ($TOOLCACHE_PLATFORM)"

echo "==> Validating pre-baked common-tool cache entries"
# These entries only pay off if their directory name matches the key the setup-*
# action looks up, and a wrong name is invisible at runtime (the action silently
# re-downloads). So assert the exact platform segment and layout each action
# expects, not just that something runnable exists.
check_toolcache helm 4 helm version --short
check_toolcache graalvm-ce-java25-linux 25 bin/java --version
if [ "$ARCH" = aarch64 ]; then
  graal_entry="/opt/hostedtoolcache/graalvm-community-jdk-25.0.2_linux-aarch64_bin/25.0.2/arm64"
  [ -f "${graal_entry}.complete" ] || fail "missing GraalVM CE 25.0.2 arm64 marker"
  mapfile -t graal_children < <(find "$graal_entry" -mindepth 1 -maxdepth 1)
  [ "${#graal_children[@]}" -eq 1 ] || fail "expected one JDK inside $graal_entry"
  graal_home=${graal_children[0]}
  "$graal_home/bin/java" --version || fail "GraalVM CE 25.0.2 arm64 not runnable"
  graal_legacy="/opt/hostedtoolcache/graalvm-ce-java25-linux/25.0.2/arm64"
  case "$(readlink "$graal_legacy")" in
    ""|/*) fail "GraalVM legacy symlink must resolve at the job container tool-cache mount" ;;
  esac
  [ -f "${graal_legacy}.complete" ] && [ "$graal_entry" -ef "$graal_legacy" ] \
    || fail "GraalVM CE 25.0.2 legacy entry must resolve to the same tool-cache directory"
fi

# setup-kubectl caches a bare binary (tc.cacheFile), so there is no bin/ subtree.
check_toolcache kubectl 1.35 kubectl version --client

# setup-protoc stores the requested version verbatim, including the leading v,
# which newest_toolcache_dir's <minor>.* glob cannot express.
protoc_entry="/opt/hostedtoolcache/protoc/v25.6/${TOOLCACHE_PLATFORM}"
[ -d "$protoc_entry" ] || fail "no tool-cache entry for protoc v25.6 (${TOOLCACHE_PLATFORM})"
[ -f "${protoc_entry}.complete" ] || fail "missing ${TOOLCACHE_PLATFORM}.complete for protoc v25.6"
"${protoc_entry}/bin/protoc" --version >/dev/null 2>&1 || fail "protoc v25.6 not runnable"

# setup-uv passes the platform explicitly, so its entries are keyed by the GNU
# arch (x86_64/aarch64) rather than TOOLCACHE_PLATFORM. Baking this one under
# arm64 would never be found.
if [ "$ARCH" = "x86_64" ]; then uv_platform="x86_64"; else uv_platform="aarch64"; fi
uv_entry=""
for d in "/opt/hostedtoolcache/uv/0.8."*"/${uv_platform}"; do
  [ -d "$d" ] || continue
  uv_entry=$(printf '%s\n%s\n' "$uv_entry" "$d" | sort -V | tail -n1)
done
[ -n "$uv_entry" ] || fail "no tool-cache entry for uv 0.8 (${uv_platform})"
[ -f "${uv_entry}.complete" ] || fail "missing ${uv_platform}.complete for uv 0.8"
"${uv_entry}/uv" --version >/dev/null 2>&1 || fail "uv 0.8 not runnable"

uv_entry="/opt/hostedtoolcache/uv/0.13.12/${uv_platform}"
[ -f "${uv_entry}.complete" ] || fail "missing uv 0.13.12 (${uv_platform}) marker"
[ "$("$uv_entry/uv" --version | cut -d' ' -f1,2)" = "uv 0.13.12" ] || fail "expected uv 0.13.12 (${uv_platform})"

echo "  OK: tool cache helm 4.2, kubectl 1.35, protoc v25.6, uv 0.8 and 0.13.12, GraalVM CE 25 ($TOOLCACHE_PLATFORM)"

echo "==> Validating Go build cache helper"
test -x /usr/local/bin/runs-fleet-testbox
GOCACHEPROG_HELPER=/usr/local/bin/runs-fleet-gocacheprog
[ -x "$GOCACHEPROG_HELPER" ] || fail "$GOCACHEPROG_HELPER missing or not executable"
# The agent engages the helper only when every user can execute it (jobs run
# as ec2-user); a tighter mode silently disables the Go build cache fleet-wide.
OWNMODE=$(stat -c '%U:%G %a' "$GOCACHEPROG_HELPER")
[ "$OWNMODE" = "root:root 755" ] || fail "$GOCACHEPROG_HELPER wrong owner/mode: $OWNMODE"
file "$GOCACHEPROG_HELPER" | grep -q "$EXPECTED_ELF" \
  || fail "$GOCACHEPROG_HELPER arch mismatch (expected $EXPECTED_ELF): $(file -b "$GOCACHEPROG_HELPER")"
# Protocol smoke as the runner user with no bucket configured (local-only):
# the capability line must come first and a close must be answered.
smoke_dir=$(sudo -u ec2-user mktemp -d)
set +e
smoke_out=$(printf '{"ID":1,"Command":"close"}\n\n' \
  | sudo -u ec2-user env RUNS_FLEET_GOCACHE_DIR="$smoke_dir/l1" "$GOCACHEPROG_HELPER" 2>&1)
smoke_rc=$?
set -e
[ "$smoke_rc" -eq 0 ] || fail "helper exited $smoke_rc on handshake+close: $smoke_out"
[ "$(echo "$smoke_out" | sed -n 1p)" = '{"ID":0,"KnownCommands":["get","put","close"]}' ] \
  || fail "helper capability line unexpected: $smoke_out"
[ "$(echo "$smoke_out" | sed -n 2p)" = '{"ID":1}' ] || fail "helper did not answer close: $smoke_out"
sudo rm -rf "$smoke_dir"
# Real builds through the helper on the oldest and newest baked toolchains: the
# second build of an unchanged module must be served from the helper's local
# tier, which is go's own GOCACHE directory, with no helper errors. This is also where a toolchain that ignored
# GOCACHEPROG would surface (no outcome line at all).
for gline in 1.24 1.26; do
  gdir=$(newest_toolcache_dir go "$gline")
  [ -n "$gdir" ] && [ -x "$gdir/bin/go" ] || fail "no runnable go ${gline} to validate GOCACHEPROG with"
  gobin="$gdir/bin/go"
  work=$(sudo -u ec2-user mktemp -d)
  sudo -u ec2-user bash -c "printf 'module hello\n\ngo ${gline}\n' > '$work/go.mod' && printf 'package main\n\nfunc main() {}\n' > '$work/main.go'"
  for run in 1 2; do
    sudo -u ec2-user env HOME=/home/ec2-user GOFLAGS= GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off \
      GOCACHE="$work/gocache" GOCACHEPROG="$GOCACHEPROG_HELPER" \
      RUNS_FLEET_GOCACHE_OUTCOME="$work/outcome" \
      "$gobin" -C "$work" build -o "$work/hello" . \
      || fail "go ${gline} build ${run} through GOCACHEPROG failed"
  done
  [ -s "$work/outcome" ] || fail "go ${gline} never started the helper (no outcome written)"
  last=$(tail -n1 "$work/outcome")
  echo "$last" | grep -qE '"hits_local":[1-9]' || fail "go ${gline}: second build served no hits through the helper: $last"
  echo "$last" | grep -qF '"errors":0' || fail "go ${gline}: helper reported errors: $last"
  # The helper shares go's own cache directory, so its records must land in GOCACHE.
  sudo -u ec2-user bash -c "ls '$work'/gocache/*/*-a >/dev/null 2>&1" \
    || fail "go ${gline}: helper stored nothing under GOCACHE ($work/gocache)"
  sudo rm -rf "$work"
done
echo "  OK: $GOCACHEPROG_HELPER (root:root 755, handshake, go 1.24 + 1.26 second-build hits)"

echo "==> Validating cache-engage helper"
HELPER=/usr/local/sbin/runs-fleet-cache-engage
HOST=results-receiver.actions.githubusercontent.com
ANCHOR=/etc/pki/ca-trust/source/anchors/runs-fleet-cache-ca.crt
[ -x "$HELPER" ] || fail "$HELPER missing or not executable"
OWNMODE=$(stat -c '%U:%G %a' "$HELPER")
[ "$OWNMODE" = "root:root 755" ] || fail "$HELPER wrong owner/mode: $OWNMODE"
bash -n "$HELPER" || fail "$HELPER has a shell syntax error"
# The helper must refuse any host other than the single results host it pins.
# Invoke it directly (not via sudo) to exercise its own validation gate; a bogus
# host is rejected before any root step is attempted.
if "$HELPER" engage bogus.example.com </dev/null 2>/dev/null; then
  fail "$HELPER accepted an unexpected host"
fi
echo "  OK: $HELPER"

echo "==> Validating cache-engage sudoers drop-in"
SUDOERS=/etc/sudoers.d/10-runs-fleet-cache
# /etc/sudoers.d is 0750 root:root, so the (ec2-user) provisioner can't stat
# files under it without sudo — inspect via sudo to avoid a false "missing".
sudo test -f "$SUDOERS" || fail "$SUDOERS missing"
OWNMODE=$(sudo stat -c '%U:%G %a' "$SUDOERS")
[ "$OWNMODE" = "root:root 440" ] || fail "$SUDOERS wrong owner/mode: $OWNMODE"
sudo visudo -cf "$SUDOERS" || fail "$SUDOERS failed visudo validation"
# Exercise the real engage->disengage path end-to-end via passwordless sudo
# (provisioners run as ec2-user): the pin lands and teardown removes it. The
# scoped rule's syntax is covered by visudo -cf above; broad AL2023 NOPASSWD
# sudo is intentionally retained, so this exercises the path without isolating
# which rule grants it. The CA on stdin drives the best-effort trust step.
echo "validate-ca" | sudo -n "$HELPER" engage "$HOST" || fail "engage via sudo failed"
grep -qF "127.0.0.1 $HOST # runs-fleet-cache" /etc/hosts || fail "pin not present after engage"
sudo -n "$HELPER" disengage "$HOST" || fail "disengage via sudo failed"
if grep -qF "$HOST" /etc/hosts; then fail "pin not removed after disengage"; fi
sudo rm -f "$ANCHOR"
sudo update-ca-trust extract 2>/dev/null || true
echo "  OK: $SUDOERS"

echo "==> Agent AMI validation passed"
