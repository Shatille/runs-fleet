# TestBox

A coding agent runs repository tests on a single-use EC2 runner through the orchestrator's HTTP MCP endpoint. The job keeps its CI environment, including service containers and workflow PATH updates, between commands. Its EC2 instance is permanently bound to that job. Ordinary PR checks still run against the committed change.

## Configure a fleet

Install the runner AMI carrying `/usr/local/bin/runs-fleet-testbox`. The runner uses SSM Run Command and needs an online SSM Agent that supports document parameter environment variables (3.3.2746.0 or newer). The instance must reach Systems Manager, the SSM message service, and the payload bucket over HTTPS. Private subnets can use interface endpoints for SSM and SSM Messages and a gateway endpoint for S3. The coding agent only needs HTTPS access to the MCP endpoint.

The opt-in Terraform example in [testbox.tf](../deploy/terraform/testbox.tf) defines the DynamoDB table with its active-boxes index, the fixed SSM document, orchestrator permissions, and a one-day S3 lifecycle rule. Supply a dedicated private bucket with versioning disabled or configure expiration of noncurrent versions too. The orchestrator signs 15-minute transfer URLs for the guest. If a result upload expires, the orchestrator issues a fresh grant and the guest returns the cached result for that operation. Restrict access to the bucket and SSM command history, which can contain temporary transfer credentials. Keep the existing managed-instance permissions on the runner role.

| Orchestrator variable | Value |
| --- | --- |
| `RUNS_FLEET_TESTBOX_TABLE` | Reservation table. Unset disables TestBox. |
| `RUNS_FLEET_TESTBOX_RESOURCE` | Public HTTPS URL ending in `/mcp`. Route that path and `/.well-known/oauth-protected-resource/mcp` to the server. |
| `RUNS_FLEET_TESTBOX_ISSUER` | OIDC issuer with discovery and JWKS. |
| `RUNS_FLEET_TESTBOX_BUCKET` | Dedicated payload and result bucket. |
| `RUNS_FLEET_TESTBOX_DOCUMENT` | Installed SSM document name, for example `runs-fleet-testbox`. |
| `RUNS_FLEET_TESTBOX_REF` | Trusted branch containing the repository's TestBox workflow. |
| `RUNS_FLEET_TESTBOX_DISPATCH_ACTOR` | GitHub App bot login used to recover a dispatch after a lost response. |

The GitHub App requires Actions write permission on participating repositories. Install [the TestBox workflow](../.github/workflows/testbox.yml) on the default branch and the configured branch. Keep its job name, unique runner label, run name, and final serving step. Adapt the setup steps to the repository. This repo builds the admin UI before the serving step. A repository that normally consumes artifacts from an earlier job must provide those artifacts during setup.

Configure the identity provider to issue signed JWT access tokens with the MCP resource URL as audience, a subject, a `testbox` scope, and a `testbox_repositories` array of exact `owner/repo` names. Issue an access-token type marker (`at+jwt` header, `typ: Bearer` payload, or `token_use: access`). Grant this scope only to principals trusted to execute code in the named repositories' CI environments. Commands run with the workflow user's environment and existing host permissions. Use a dedicated application registration for unattended agents.

## Agent flow

```mermaid
sequenceDiagram
    participant A as Coding agent
    participant O as runs-fleet orchestrator
    participant G as GitHub Actions
    participant S as AWS Systems Manager
    participant B as S3
    participant V as Single-use private VM
    A->>O: MCP launch with bearer token, repository, and key
    O->>G: Dispatch TestBox workflow
    O->>V: Provision fresh EC2 runner for selected job
    G-->>V: Runner picks up job and starts guest
    A->>O: MCP sync, run, or host_stats
    O->>S: Send scoped operation ticket
    V->>S: SSM Agent receives ticket over outbound HTTPS
    V->>B: Fetch signed operation
    V->>V: Relay to guest in the workflow directory
    V->>B: Upload result with scoped grant
    A->>O: MCP result
    O->>B: Read operation result
    O-->>A: Exit code and output
    A->>O: MCP stop
    O->>V: Terminate instance via EC2 API
    O->>G: Cancel workflow and confirm completion
```

The bearer token authenticates each MCP request at the orchestrator. The orchestrator uses its AWS task role for SSM, and the VM uses its managed-instance role to receive commands. A client reconnects with the same principal and box ID. Multiple authorized connections can poll the same box. DynamoDB admits one workspace mutation at a time, and the guest coalesces duplicate operation IDs.

1. Call `launch` with `repo` and a stable `key`. Reuse the key when retrying. Keep the returned box ID.
2. Call `connect` with `box` until the state is `ready`. Reconciliation is shared across clients and refreshes at most once per 30 seconds per state. A definitive dispatch rejection returns a closed box with a reason. The orchestrator only provisions the selected workflow run. The guest starts in the workflow's working directory. If setup fails, the box enters `stopping` and reports the failed step in `reason` when GitHub supplies it. The reason remains available after cleanup.
3. From the local checkout, run `python3 scripts/testbox-sync.py BOX_ID OPERATION_ID` and pass the resulting JSON as the arguments to `sync`. The helper captures changes against HEAD, including staged and unstaged edits, untracked nonignored files and deletions. The local base commit must match the guest checkout. Poll `result` before starting the next workspace operation. Each sync replaces the previous patch against that base. If a command edits tracked sources, restore those changes in the guest before syncing. The helper encodes patch bytes as base64 so non-UTF-8 text and binary changes survive transfer.
4. Call `run` with `box`, a new `id`, and `command`. Call `result` with the same box and operation ID until it returns `exit_code` and combined `output`. The service stages payloads in S3. Serialized requests are limited to 8 MiB and captured output to 1 MiB. A truncated result carries `truncated: true`.
5. During execution, `host_stats` submits a separate sample. Its result includes human-readable `output` and a `host_stats` object. On the Linux runner, `load_average` contains the 1-, 5-, and 15-minute averages, `memory_available_bytes` reports available host memory, and `disk_available_bytes` reports available space on the workspace filesystem. Up to 16 CPU-ranked `processes` carry `pid`, `cpu_percent`, `rss_kib`, and `command`. `cancel` takes its own request ID and a `target` operation ID. Retrieve either result the same way.
6. Call `stop`. Poll `connect` for `closed`. Disconnecting an MCP client leaves the job available to the same principal. An idle box expires after 10 minutes and the absolute lifetime is 60 minutes from reservation. Each new job gets a fresh instance.

One workspace mutation can run at a time. Retry an uncertain submission with the same operation ID and identical arguments. A new operation ID requests a new execution. Closed reservations retain their launch keys to prevent accidental resurrection. An explicit EC2 stop or termination starts cleanup. A missing-instance response must recur at least three minutes after the first, with no intervening observation of the instance. A periodic sweep reconciles active boxes and reaps expired instances tagged for this deployment.

## Run the end-to-end test

From the repository root:

```sh
go test -race ./pkg/testbox -run 'TestEndToEnd|TestWorkflowFleetWithProviderAPIs' -count=1
```

The test builds and starts the actual guest executable, negotiates MCP over HTTP, validates signed tokens against a local issuer, and drives the AWS SDK against loopback service doubles. It verifies a failed test, local patch sync, a passing rerun, host metrics, reconnect through another handler, denied access for another principal, and isolation of two simultaneously active checkouts. The test drives the production workflow adapter, stops one guest while the other remains available, and waits for the mocked EC2 API to confirm termination and GitHub to report completion. The second guest is left idle for the sweeper. The provisioning adapter test additionally exercises GitHub App dispatch and discovery, runner binding, cancellation, and EC2 termination confirmation against mocked provider APIs. No cloud account is needed.
