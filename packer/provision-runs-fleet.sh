#!/bin/bash
set -e

# Translate the kernel arch into Docker's platform naming for the ECR pull.
# The actions/runner binary itself, its OS deps, and the language toolchains
# now live in the base AMI (see packer/provision-base.sh).
case "$(uname -m)" in
  x86_64)  DOCKER_ARCH="amd64" ;;
  aarch64) DOCKER_ARCH="arm64" ;;
  *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac
echo "==> Building runs-fleet layer for ${DOCKER_ARCH}"

echo "==> Advancing the OS to the newest AL2023 release snapshot"
# Repeated from provision-base.sh on purpose: the Trivy gate runs in THIS layer,
# and runner AMIs are rebuilt far more often than base AMIs, so a CVE published
# after the last base bake would fail the gate with nothing in this build able to
# fix it. A no-op when the base is current. See the base script for why
# --releasever is needed; provision-prune-kernels.sh removes the superseded
# kernel just before the scan.
sudo dnf upgrade -y --releasever=latest \
  || { echo "OS snapshot upgrade failed"; exit 1; }

echo "==> Creating runs-fleet agent directory"
sudo mkdir -p /opt/runs-fleet
sudo chown ec2-user:ec2-user /opt/runs-fleet

echo "==> Extracting agent binary from ECR image"
# Get AWS account ID and region
ACCOUNT_ID=$(aws sts get-caller-identity --query Account --output text)
REGION="ap-northeast-1"
ECR_REGISTRY="${ACCOUNT_ID}.dkr.ecr.${REGION}.amazonaws.com"
ECR_REPOSITORY="${ECR_REPOSITORY:-runs-fleet-runner}"
RUNNER_IMAGE="${ECR_REGISTRY}/${ECR_REPOSITORY}:latest"

# Authenticate to ECR
aws ecr get-login-password --region ${REGION} | sudo docker login --username AWS --password-stdin ${ECR_REGISTRY}

# Pull the runner image for current architecture
sudo docker pull --platform linux/${DOCKER_ARCH} ${RUNNER_IMAGE}

# Extract the agent binary, the buildx cache shim, the mirror proxy and the Go
# build cache helper from the image
CONTAINER_ID=$(sudo docker create ${RUNNER_IMAGE})
sudo docker cp ${CONTAINER_ID}:/usr/local/bin/runs-fleet-agent /opt/runs-fleet/runs-fleet-agent
sudo docker cp ${CONTAINER_ID}:/usr/local/bin/runs-fleet-buildx-shim /tmp/runs-fleet-buildx-shim
sudo docker cp ${CONTAINER_ID}:/usr/local/bin/runs-fleet-mirror-proxy /tmp/runs-fleet-mirror-proxy
sudo docker cp ${CONTAINER_ID}:/usr/local/bin/runs-fleet-testbox /tmp/runs-fleet-testbox
sudo install -m 0755 -o root -g root /tmp/runs-fleet-testbox /usr/local/bin/runs-fleet-testbox
sudo rm -f /tmp/runs-fleet-testbox
sudo docker cp ${CONTAINER_ID}:/usr/local/bin/runs-fleet-gocacheprog /tmp/runs-fleet-gocacheprog
sudo docker rm ${CONTAINER_ID}

sudo chmod +x /opt/runs-fleet/runs-fleet-agent
sudo chown ec2-user:ec2-user /opt/runs-fleet/runs-fleet-agent

# Install the transparent buildx layer-cache shim as the docker-buildx CLI
# plugin. /usr/local/lib/docker/cli-plugins precedes the OS plugin dir in
# docker's search order, so this shadows the packaged buildx without touching
# it. The shim discovers and execs the real plugin at runtime; the path is
# recorded here (with a compiled-in fallback search list in the shim). The
# feature stays inert until the orchestrator injects the cache env vars.
echo "==> Discovering the real docker-buildx plugin path"
REAL_BUILDX=""
for candidate in \
  /usr/libexec/docker/cli-plugins/docker-buildx \
  /usr/lib/docker/cli-plugins/docker-buildx \
  /usr/local/libexec/docker/cli-plugins/docker-buildx \
  /root/.docker/cli-plugins/docker-buildx; do
  if [ -x "$candidate" ]; then
    REAL_BUILDX="$candidate"
    break
  fi
done
if [ -z "$REAL_BUILDX" ]; then
  echo "WARNING: no packaged docker-buildx found; the shim will fall back to its compiled-in search list at runtime" >&2
fi

echo "==> Installing buildx cache shim as the docker-buildx CLI plugin"
sudo mkdir -p /usr/local/lib/docker/cli-plugins
sudo install -m 0755 -o root -g root /tmp/runs-fleet-buildx-shim /usr/local/lib/docker/cli-plugins/docker-buildx
sudo rm -f /tmp/runs-fleet-buildx-shim
# Record the real plugin path for the shim to exec (empty file is tolerated —
# the shim falls back to its search list).
printf '%s\n' "$REAL_BUILDX" | sudo tee /opt/runs-fleet/buildx-real-path > /dev/null
sudo chmod 0644 /opt/runs-fleet/buildx-real-path

# The transparent cache interceptor binds 127.0.0.1:443 (the results host is
# pinned there); grant the agent CAP_NET_BIND_SERVICE so it can bind a low port
# without running as root.
echo "==> Granting agent CAP_NET_BIND_SERVICE for the cache interceptor"
sudo setcap 'cap_net_bind_service=+ep' /opt/runs-fleet/runs-fleet-agent
# Full engagement also edits /etc/hosts (pin the results host) and the system
# trust store — both root-only. Rather than run the agent as root, bake a
# root-owned engage helper and grant ec2-user a scoped NOPASSWD sudoers rule for
# exactly that helper; the agent (ec2-user) invokes it after its listener is
# healthy and removes the pin on teardown, so fail-open is preserved. The helper
# lives in /usr/local/sbin (root-owned), NOT under /opt/runs-fleet (ec2-user-owned),
# so it can't be swapped out to escalate through the sudoers grant.
echo "==> Installing root-owned cache-engage helper"
sudo install -m 0755 -o root -g root /tmp/cache-engage.sh /usr/local/sbin/runs-fleet-cache-engage

echo "==> Installing scoped sudoers drop-in for cache-engage"
sudo install -m 0440 -o root -g root /tmp/sudoers-cache-engage /etc/sudoers.d/10-runs-fleet-cache
# Fail the build (before snapshot) on a malformed drop-in rather than at boot.
sudo visudo -cf /etc/sudoers.d/10-runs-fleet-cache

echo "==> Installing Go build cache helper"
# The agent sets GOCACHEPROG to this path only when every user can execute the
# file (jobs run as ec2-user; the file is root-owned), because cmd/go treats a
# helper it cannot exec as fatal. The 0755 here is therefore load-bearing: a
# tighter mode silently disables the Go build cache on every job.
sudo install -m 0755 -o root -g root /tmp/runs-fleet-gocacheprog /usr/local/bin/runs-fleet-gocacheprog
sudo rm -f /tmp/runs-fleet-gocacheprog

echo "==> Installing Docker Hub mirror proxy"
# The port is defined once here: the unit passes it to the proxy, the
# readiness poll and dockerd's mirror config, so nothing re-states it.
MIRROR_PORT=8989
sudo install -m 0755 -o root -g root /tmp/runs-fleet-mirror-proxy /usr/local/sbin/runs-fleet-mirror-proxy
sudo rm -f /tmp/runs-fleet-mirror-proxy

# Type=simple marks the unit started the instant the process forks, but the
# proxy resolves a region and calls ECR before it binds. Without this poll the
# Before= ordering below would not actually protect the units that pull images
# at boot, whose pulls would race the listener and fall through to Docker Hub.
sudo tee /usr/local/sbin/runs-fleet-mirror-ready > /dev/null <<'READY'
#!/bin/bash
# usage: runs-fleet-mirror-ready <port> [timeout-seconds]
set -uo pipefail
PORT="${1:?port required}"
DEADLINE=$(( $(date +%s) + ${2:-30} ))
while [ "$(date +%s)" -lt "$DEADLINE" ]; do
  if (exec 3<>"/dev/tcp/127.0.0.1/${PORT}") 2>/dev/null; then
    exit 0
  fi
  sleep 0.2
done
echo "mirror proxy is not listening on 127.0.0.1:${PORT}" >&2
exit 1
READY
sudo chmod 0755 /usr/local/sbin/runs-fleet-mirror-ready
sudo chown root:root /usr/local/sbin/runs-fleet-mirror-ready

# Baked unconditionally, inert until ConditionPathExists passes. Root-run so
# the port is bound before job code (ec2-user) could squat it; root-owned in
# /usr/local/sbin like the cache-engage helper so workflow code can't swap it.
sudo tee /etc/systemd/system/runs-fleet-mirror-proxy.service > /dev/null <<MIRROR
[Unit]
Description=Local Docker Hub mirror via ECR pull-through cache
ConditionPathExists=/opt/runs-fleet/mirror-env
# dockerd owns the bridge the proxy binds for BuildKit, so it must exist first.
After=docker.service
Requires=docker.service
Before=binfmt-qemu.service buildx-setup.service runs-fleet-agent.service
# The proxy exits rather than serve without its required address, so a slow
# start can cost several restarts. Without this, the default burst of 5 in 10s
# latches the unit failed and the runner silently loses the mirror for its
# whole life — the exact silent fallback this unit exists to prevent.
StartLimitIntervalSec=0

[Service]
Type=simple
Environment=AWS_REGION=${REGION}
EnvironmentFile=/opt/runs-fleet/mirror-env
ExecStart=/usr/local/sbin/runs-fleet-mirror-proxy -listen 127.0.0.1:${MIRROR_PORT}
# Leading "-": this is an ordering barrier, not a health check. Systemd still
# waits for it, so Before= means "listening" on the happy path, but a proxy
# that is merely slow (throttled ECR discovery on a fleet-wide boot) must not
# be killed and restarted forever — binding late beats never binding.
ExecStartPost=-/usr/local/sbin/runs-fleet-mirror-ready ${MIRROR_PORT}
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
MIRROR
sudo systemctl daemon-reload
sudo systemctl enable runs-fleet-mirror-proxy.service

# The two files that activate the mirror path (see packer/README.md): the
# proxy's environment and the dockerd mirror config. The BuildKit mirror config
# is written at boot by the proxy itself.
if [ -n "${ECR_PULL_THROUGH_ENDPOINT:-}" ]; then
  echo "==> Enabling Docker Hub mirror via ${ECR_PULL_THROUGH_ENDPOINT}"
  case "$ECR_PULL_THROUGH_ENDPOINT" in
    https://*/*) ;;
    *) echo "ECR_PULL_THROUGH_ENDPOINT must be https://<registry-host>/<rule-prefix>, got '${ECR_PULL_THROUGH_ENDPOINT}'"; exit 1 ;;
  esac
  sudo tee /opt/runs-fleet/mirror-env > /dev/null <<MIRRORENV
ECR_PULL_THROUGH_ENDPOINT=${ECR_PULL_THROUGH_ENDPOINT}
MIRRORENV
  sudo chmod 0644 /opt/runs-fleet/mirror-env
  sudo install -d -m 0755 /etc/docker
  # dockerd shares the host's netns, so loopback reaches the mirror. BuildKit
  # does not — see the template below.
  sudo tee /etc/docker/daemon.json > /dev/null <<DAEMONJSON
{
  "registry-mirrors": ["http://127.0.0.1:${MIRROR_PORT}"],
  "insecure-registries": ["127.0.0.1:${MIRROR_PORT}"]
}
DAEMONJSON
  # /opt/runs-fleet/buildkitd.toml is NOT baked. buildx's docker-container
  # driver runs buildkitd in a bridge container where 127.0.0.1 is its own, so
  # the config has to name the bridge gateway — an address dockerd only picks
  # at runtime. The proxy writes the file from the address it actually bound,
  # covering every pull-through rule it discovered, so the config and the
  # listener can never name different addresses.
fi

# Cleanup Docker image to save space
sudo docker rmi ${RUNNER_IMAGE} || true

echo "==> Creating runs-fleet agent systemd service"
sudo tee /etc/systemd/system/runs-fleet-agent.service > /dev/null <<'EOF'
[Unit]
Description=runs-fleet Agent
After=network-online.target amazon-ssm-agent.service docker.service
Wants=network-online.target
Requires=docker.service

[Service]
Type=simple
User=ec2-user
Group=ec2-user
WorkingDirectory=/opt/runs-fleet
EnvironmentFile=/opt/runs-fleet/env
# Point the Actions runner at the pre-populated tool cache (see provision-base.sh)
# so actions/setup-python resolves the baked interpreters offline instead of trying
# to download CPython for AL2023 (which its manifest doesn't provide). The agent
# passes its environment through to run.sh, so the runner derives RUNNER_TOOL_CACHE
# from this.
Environment=AGENT_TOOLSDIRECTORY=/opt/hostedtoolcache
# Give pipx a global bin dir (see provision-base.sh) and put it on the job PATH so a
# `pipx install <tool>` launcher (poetry, black, …) is found — matching GitHub-hosted.
# The PATH here is the service default with /opt/pipx/bin prepended; the agent passes
# its environment through to run.sh, so job steps inherit it.
Environment=PIPX_HOME=/opt/pipx
Environment=PIPX_BIN_DIR=/opt/pipx/bin
Environment=PATH=/opt/pipx/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin
# actions/setup-dotnet hard-defaults its install root to root-owned /usr/share/dotnet,
# which the job user cannot create; this is the only override it reads (and it must be
# set before the action loads). The action puts the install on the job PATH itself, so
# /opt/dotnet is deliberately absent from PATH above — nothing is baked there.
Environment=DOTNET_INSTALL_DIR=/opt/dotnet
ExecStart=/opt/runs-fleet/runs-fleet-agent
Restart=no
StandardOutput=journal
StandardError=journal

[Install]
WantedBy=multi-user.target
EOF

echo "==> Installing boot helper library"
sudo cp /tmp/boot-lib.sh /opt/runs-fleet/boot-lib.sh
sudo chmod 0644 /opt/runs-fleet/boot-lib.sh
sudo chown ec2-user:ec2-user /opt/runs-fleet/boot-lib.sh

echo "==> Installing agent bootstrap script"
sudo cp /tmp/agent-bootstrap.sh /opt/runs-fleet/agent-bootstrap.sh
sudo chmod +x /opt/runs-fleet/agent-bootstrap.sh
sudo chown ec2-user:ec2-user /opt/runs-fleet/agent-bootstrap.sh

echo "==> Installing cloud-init per-boot script"
sudo mkdir -p /var/lib/cloud/scripts/per-boot
sudo cp /tmp/cloud-init-boot.sh /var/lib/cloud/scripts/per-boot/runs-fleet-bootstrap.sh
sudo chmod +x /var/lib/cloud/scripts/per-boot/runs-fleet-bootstrap.sh


echo "==> Cleaning up"
sudo rm -rf /tmp/*

echo "==> runs-fleet runner AMI provisioning complete"
echo "    - Agent binary: extracted from ECR"
echo "    - Buildx cache shim: installed as docker-buildx CLI plugin (real plugin: ${REAL_BUILDX:-<fallback search list>})"
echo "    - Systemd service: runs-fleet-agent.service"
echo "    - Go build cache helper: /usr/local/bin/runs-fleet-gocacheprog"
