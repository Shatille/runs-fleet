# Workflow Configuration

Replace GitHub-hosted runners with runs-fleet by changing the `runs-on` field:

```yaml
# Before (GitHub-hosted)
runs-on: ubuntu-latest

# After (runs-fleet)
runs-on: "runs-fleet/cpu=2/arch=arm64"
```

The bare `runs-fleet` marker is the only required token; run_id is read from the
webhook payload. The legacy `runs-fleet=${{ github.run_id }}/...` form remains
fully supported (its run_id segment is now optional and ignored — the webhook is
authoritative).

## Label Reference

| Label | Description |
|-------|-------------|
| `runs-fleet` | Runner marker (required). Legacy `runs-fleet=<run-id>/...` still works |
| `cpu=<n>` | vCPU count (default: 2). Defaults to a 2x range (e.g., `cpu=4` → 4-8 vCPUs) |
| `cpu=<min>+<max>` | Explicit vCPU range for spot diversification |
| `ram=<n>` | Minimum RAM in GB (no auto-range, unlike `cpu=`) |
| `ram=<min>+<max>` | Explicit RAM range in GB |
| `arch=<arch>` | Architecture: `arm64` or `amd64` (omit to let runs-fleet pick) |
| `family=<list>` | Instance families (e.g., `family=c7g+m7g`) |
| `gen=<n>` | Instance generation (1-10). E.g., `gen=8` for Graviton4. Default: any generation |
| `disk=<size>` | Disk size in GiB (1-16384) |
| `throughput=<n>` | gp3 root volume throughput in MiB/s (125-750). Forces a cold start |
| `pool=<name>` | Warm pool name (must be ≤63 chars; alphanumeric, `-`, `_`) |
| `spot=false` | Force on-demand for cold-start (warm pool is always on-demand) |

> **Asymmetry note:** `cpu=N` automatically expands to a `N..2N` range to enable spot diversification. `ram=N` does **not** — it's interpreted as a minimum only, with no upper bound. If you want a bounded RAM range, use `ram=min+max` explicitly.

## Instance Selection

runs-fleet uses flexible specs to select instances dynamically via EC2 Fleet:

```yaml
# 4 vCPUs with bounded diversification (matches 4-8 vCPUs by default)
runs-on: "runs-fleet/cpu=4/arch=arm64"

# Explicit CPU range for wider spot diversification
runs-on: "runs-fleet/cpu=4+16/arch=arm64"

# Pin exact CPU count (still diversifies across families)
runs-on: "runs-fleet/cpu=4+4/arch=arm64"

# Specific families for workload requirements
runs-on: "runs-fleet/cpu=4/family=c7g+m7g/arch=arm64"

# Pin instance generation (e.g., Graviton4)
runs-on: "runs-fleet/cpu=4/arch=arm64/gen=8"

# Architecture-agnostic: runs-fleet picks the cheaper-on-spot arch at launch
runs-on: "runs-fleet/cpu=4"
```

### CPU Range Behavior

When you specify `cpu=N` without a max, runs-fleet defaults to a 2x range (`N` to `2*N` vCPUs) to enable bounded spot diversification:

| Label | Matches |
|-------|---------|
| `cpu=2` | 2-4 vCPUs |
| `cpu=4` | 4-8 vCPUs |
| `cpu=8` | 8-16 vCPUs |
| `cpu=4+4` | Exactly 4 vCPUs (but still picks across compatible families) |
| `cpu=4+16` | 4-16 vCPUs |

EC2 Fleet's `price-capacity-optimized` strategy then selects from the matching pool.

### Architecture omission

When `arch` is omitted, runs-fleet does **not** submit both architectures to EC2 Fleet simultaneously. Instead, it queries average spot prices for each candidate arch and picks the cheaper one up front; only that arch's launch template is submitted to Fleet. If the spot price fetch fails, runs-fleet defaults to `arm64`.

If you want hard control over architecture, set `arch=arm64` or `arch=amd64` explicitly.

**Default families per arch:** the instance catalog is discovered from EC2 (`DescribeInstanceTypes`) at startup and every 24 hours, and the defaults are derived from it rather than listed by hand:
- the compute (`c`) and general-purpose (`m`) families of each vendor (Intel, AMD, Graviton), each within two generations of the newest family of the same class and vendor, e.g. `c6i`–`c8i`, `c6a`–`c8a`, `c7g`–`c9g`; a new `c` generation does not retire any `m` or `r` family;
- on arm64 only, the newest Graviton memory-optimized (`r`) family, e.g. `r8g`;
- with no arch, both architectures' defaults.

A newly launched generation joins the defaults on the next refresh, and the oldest generation of that class and vendor drops out (it stays selectable with `family=`). Until the first discovery succeeds, the orchestrator serves a compiled-in seed catalog and retries discovery every 5 minutes.

Discovered sizes under 4 GiB RAM are never selectable, in any family: `c7a.medium` and `c8a.medium` (1 vCPU, 2 GiB) are skipped, while `m8a.medium` (1 vCPU, 4 GiB) is admitted, so `cpu=1/arch=amd64` lands on `m8a.medium`. The seed's Graviton `.medium` compute sizes (2 GiB) stay in the catalog.

The x86 high-memory families (`r6i`, `r7i`, `r8i`, `r8a`, and AMD `r6a`/`r7a`) are in the catalog but not in the defaults; request them with `family=`. `gen=8` with `arch=amd64` selects the Intel (`c8i`, `m8i`) and AMD (`c8a`, `m8a`) 8th-generation defaults, and `gen=9` with `arch=arm64` selects Graviton5 (`c9g`, `m9g`).

Two kinds of family are opt-in only, via `family=`:
- Burstable families (`t3`, `t4g`, `t8i`, `t9g`): their price-weighted selection made t3.medium dominate warm pools. Because of the 4 GiB floor, `t8i` and `t9g` start at `.medium` (2 vCPU, 4 GiB).
- Local-NVMe `d` variants (e.g. `c8gd`, `m7ad`): the agent does not mount their instance-store disks yet, so they run on EBS only.

## Custom Disk Size

Disk size: `disk=<size>` in GiB (1-16384):

```yaml
runs-on: "runs-fleet/cpu=4/arch=arm64/disk=200"
```

## Root Volume Throughput

To request 250 MiB/s on the gp3 root volume and keep the launch template's disk size, use `throughput=250` alone.

```yaml
runs-on: "runs-fleet/cpu=4/throughput=250"
```

To set both the disk size and throughput, combine the selectors.

```yaml
runs-on: "runs-fleet/cpu=4/disk=100/throughput=250"
```

The selector accepts whole numbers from 125 to 750 MiB/s. The upper bound keeps gp3 at its included 3,000 IOPS. AWS [charges for throughput above 125 MiB/s](https://aws.amazon.com/ebs/pricing/). The instance's EBS bandwidth can limit actual throughput.

Any explicit `throughput=` value, including 125, forces a new instance because warm runners already have a provisioned disk. This takes precedence over `pool=` and pools derived from aliases. Omit `throughput=` to keep normal pool routing and storage defaults.

For throughput-only requests, the orchestrator reads the selected launch template with `ec2:DescribeLaunchTemplateVersions` to preserve its root volume size.

## Build Cache

runs-fleet ships a drop-in, S3-backed implementation of the GitHub Actions cache. **You don't need to change your workflow** — `actions/cache` and the cache-enabled setup actions work exactly as they do on GitHub-hosted runners. No tokens, URLs, or extra configuration are required:

```yaml
steps:
  # actions/cache works unchanged
  - uses: actions/cache@v4
    with:
      path: ~/.cache/go-build
      key: ${{ runner.os }}-go-${{ hashFiles('**/go.sum') }}

  # setup-* actions with built-in caching also just work
  - uses: actions/setup-go@v5
    with:
      go-version: "1.25"
      cache: true
```

Behind the scenes runs-fleet transparently serves both cache protocols — the legacy `ACTIONS_CACHE_URL` API and the newer protocol used by `actions/cache@v4`+ — from its own S3 bucket.

What to know:

- **Isolation:** Cache entries are scoped per repository (`owner/repo`). Repositories cannot read each other's caches.
- **Eviction:** Entries expire 14 days after their last write. Unlike GitHub-hosted runners there is no ~10 GB per-repo size cap — but treat caching as an optimization, not guaranteed storage.
- **Go build cache stays fresh:** `actions/setup-go` with `cache: true` normally restores the first snapshot it ever saved for a given `go.sum` and never saves again, so its go-build cache goes stale with every commit. runs-fleet answers an exact hit on a `setup-go-*` entry older than 24 hours with a marked key, so the action re-saves at the end of that job and the cache tracks the last day of commits. No workflow change needed. Jobs that start concurrently while the entry is stale each re-save once; after the first save lands, later jobs see a fresh entry.
- **Architecture:** `arm64` and `amd64` runners keep separate caches (the runner OS/arch folds into the cache key), so a `arch=arm64`/`arch=amd64` matrix won't cross-contaminate — same as GitHub-hosted behavior.
- **Best-effort:** Caching is fail-open. If the cache backend is unreachable the job still runs (just without a cache hit); it never fails the build.

### Automatic Go build caching

Go's own build cache is also shared across jobs with **zero workflow changes**.
Runners set `GOCACHEPROG` to a runs-fleet helper, so every `go build`, `go
test` and `go vet` stores each compiled package under Go's content hash of its
inputs and fetches it back on the next job that needs the same package, in
this repo or on another branch. Unlike `actions/setup-go`'s tarball, nothing
goes stale: a package is a hit exactly when its inputs are unchanged.

What to know:

- **Works with Go 1.24 and later.** Older toolchains ignore the helper and
  keep their default local cache.
- **Isolation:** entries are scoped per repository, like the Actions cache.
- **Opt out per workflow:** set `GOCACHEPROG: ""` in `env:` at the job or step
  level to use Go's default local cache for that job. It reads the same
  directory the helper fills, so a mixed job loses nothing.
- **Fail-open:** if the bucket is unreachable or the helper is missing, `go`
  runs with a per-job local cache and the job still passes. A flaky remote is
  abandoned for the rest of the `go` command after five consecutive failures.
- **Your own Go cache step keeps working:** the helper keeps its local copies
  in Go's cache directory (`~/.cache/go-build`, or wherever `GOCACHE` points)
  in Go's own format. Whatever `actions/setup-go` or an `actions/cache` step
  restores there is served straight from disk, and only what is missing comes
  from the shared cache; what the step saves is what the job used. Entries
  unused for five days are dropped, as Go itself would. Such a step is
  optional: it trades restore and save time for fewer downloads, so keep the
  archive small or leave it out.
- **Enablement** is an operator setting (`RUNS_FLEET_GOCACHE_ENABLED`, with a
  per-repo allowlist), so check with your fleet operator whether your repo is
  covered.

### Automatic Docker layer caching

The same cache system also covers Docker layer caches: `docker buildx build`
(and `docker build`, which aliases to it) gets S3-backed layer caching with
**zero workflow changes** — no `cache-from`/`cache-to`, no registry, no extra
steps:

```yaml
steps:
  - uses: docker/setup-buildx-action@v3
  - uses: docker/build-push-action@v6
    with:
      push: true
      tags: my-registry/my-image:latest
      # no cache-from / cache-to needed — layers are cached transparently
```

What to know:

- **Zero client changes:** a runner-side shim shadows the `docker-buildx` CLI
  plugin and appends `--cache-from`/`--cache-to type=s3,...` for you. If you
  already set your own `cache-from`/`cache-to`, the shim never touches the
  invocation — your config always wins.
- **Opt out per workflow:** set `RUNS_FLEET_BUILD_CACHE=off` (env at the job or
  step level) to disable injection for that job.
- **Fail-safe:** every uncertain or unsupported case is a pure passthrough. The
  shim resolves the active builder the same way buildx does (`--builder` flag,
  then `BUILDX_BUILDER`, then the builder selected via `docker buildx create
  --use`) and engages only when that builder's driver can export a cache
  (`docker-container`, `kubernetes`, `remote`). A build on the default Docker
  driver (which cannot export a cache) is left untouched — the
  `docker/setup-buildx-action` step in the example above is what provides the
  container builder.
- **Scope:** the layer cache is keyed per repository and per platform. Scoping is
  conventional (shared bucket IAM), not cryptographically enforced like the
  Actions cache above — appropriate for a same-org fleet.
- **Out of scope:** `docker compose build` does not route through the CLI plugin,
  so it is not cached by this mechanism.

## Examples

### Basic CI workflow

```yaml
name: CI
on: [push, pull_request]

jobs:
  test:
    runs-on: "runs-fleet/cpu=4/arch=arm64"
    steps:
      - uses: actions/checkout@v5
      - run: make test
```

### Fast start with warm pool

```yaml
jobs:
  build:
    # Pool provides ~10s start time vs ~60s cold start
    runs-on: "runs-fleet/cpu=4/arch=arm64/pool=default"
```

### AMD64 for x86-specific builds

```yaml
jobs:
  build-amd64:
    runs-on: "runs-fleet/cpu=4/arch=amd64"
```

### Force on-demand instance (cold-start)

```yaml
jobs:
  critical-deploy:
    # Skip spot for cold-start jobs that can't tolerate interruption
    # (warm pool jobs are always on-demand)
    runs-on: "runs-fleet/cpu=4/arch=arm64/spot=false"
```

> **Note:** `spot=false` is case-sensitive. `spot=False` or `spot=0` will **not** disable spot — only the literal lowercase `false` does.

### Matrix build

```yaml
jobs:
  build:
    strategy:
      matrix:
        arch: [arm64, amd64]
    runs-on: "runs-fleet/cpu=4/arch=${{ matrix.arch }}"
```

### Recovery keeps placement requirements

Native-label retries restore CPU, RAM, architecture, family and generation requirements before selecting a warm runner or launching a replacement.
Disk size is restored for cold-start launch; the existing warm-pool matcher does not filter instances by disk size.
A mixed pool can contain smaller instances and other architectures; a retry does not make those instances eligible for a more demanding label.

Native `runs-fleet/...` labels are parsed again before dispatching a recovered job, and custom-alias labels are re-resolved through the configured `RUNS_FLEET_LABEL_ALIASES` rules.
If an alias rule was removed and the retry carries no resolved placement fields, recovery does not infer a request from the instance type: a registration label and a selected instance type cannot reconstruct options such as a custom disk size.
Such messages are left for queue redelivery and dead-letter handling instead of registering their label on arbitrary hardware.
Recovery preserves the on-demand retry policy and the original GitHub registration label.

### Ephemeral pools (auto-created)

Ephemeral pools are automatically created when a job references a pool that doesn't exist. They inherit instance specs from the first job that references them:

```yaml
jobs:
  build:
    # Pool "my-project" created automatically if it doesn't exist
    # Inherits cpu/ram/arch from this job's labels
    runs-on: "runs-fleet/cpu=4/arch=arm64/pool=my-project"
```

Ephemeral pool behavior:
- Auto-scale `DesiredStopped` based on **p90** concurrent jobs over a 1-hour rolling window. Stopped instances start quickly when claimed, but the pool keeps `DesiredRunning=0` for ephemeral pools — so a sudden one-off concurrency spike beyond p90 still pays the cold-start cost.
- Deleted after 4 hours of inactivity
- Don't override explicitly configured pools in DynamoDB
