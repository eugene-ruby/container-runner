# HTTP API v1

All mutations are synchronous. There are no operation IDs, queues, workers, callbacks, or automatic retries. Every `/v1` request needs `Authorization: Bearer <API_KEY>`. `/health` is public. Bodies on create endpoints require `Content-Type: application/json`, support at most 1 MiB, and reject unknown fields or multiple JSON values. Success/error bodies are JSON with `Cache-Control: no-store`; successful DELETE has no body.

Job path `:id` always means a canonical public UUID, never an internal SQLite integer. UUID input is case-insensitive and normalized to lowercase. The nil UUID is invalid. Container/volume names match `[a-zA-Z0-9][a-zA-Z0-9_.-]{0,62}` and are case-sensitive. Names are logical identifiers with no application semantics. At most 128 volumes, mounts, or port mappings and 1024 environment entries are accepted per relevant create request.

## Routes

| Method | Path | Success | Meaning |
| --- | --- | --- | --- |
| GET | `/health` | 200 | SQLite and Linux Docker Engine accessible; 503 otherwise |
| POST | `/v1/jobs` | 201 Job | Register and create Job resources |
| GET | `/v1/jobs` | 200 Job list | History, optional status filter, pagination |
| GET | `/v1/jobs/:id` | 200 Job | Metadata plus fresh resource observations |
| DELETE | `/v1/jobs/:id` | 204 | Explicit cascade cleanup |
| POST | `/v1/jobs/:id/containers` | 201 Container | Create without starting |
| GET | `/v1/jobs/:id/containers/:name` | 200 Container | Metadata plus runtime observation |
| POST | `/v1/jobs/:id/containers/:name/start` | 200 Container | Start process; do not wait for readiness or exit |
| POST | `/v1/jobs/:id/containers/:name/stop` | 200 Container | Stop running process, grace period 10 seconds then Docker kill |
| GET | `/v1/jobs/:id/containers/:name/logs` | 200 Logs | Bounded stdout/stderr snapshot |
| DELETE | `/v1/jobs/:id/containers/:name` | 204 | Remove container and release reservations |

Create success includes `Location` pointing to the new resource. Start/stop/DELETE need no request body. Start/stop require an active Job and a nondeleted container. Starting an already running container or stopping an already stopped/exited container succeeds with 200. Starting an exited container runs the same Docker container again; it is not recreated. DELETE force-removes owned running containers. Repeating DELETE on a retained deleted resource succeeds with 204 when cleanup confirms absence and no other errors occur. A never-registered or expired identifier/name returns 404.

POST with an existing Job UUID or container name returns 409 regardless of payload differences, including deleted registrations while retained. There is no payload fingerprint or idempotent create. Concurrent mutations on the same Job serialize. Different Jobs can run concurrently; host port reservations are globally exclusive.

## Create Job

```json
{
  "public_id": "019b0000-0000-7000-8000-000000000001",
  "volumes": [{"name": "workspace"}]
}
```

`public_id` is required and supplied by Actor. `volumes` may be omitted, null, or empty. Volume names must be unique; the volume set is immutable. Runner creates one standard bridge network even for a Job with no volumes or containers. The initial durable status is `creating`; it becomes `active` after confirmed resource creation.

## Create Container

```json
{
  "name": "service",
  "image": "example/service:local",
  "command": ["serve"],
  "entrypoint": null,
  "env": {"APP_ENV": "production"},
  "volumes": [{"name": "workspace", "target": "/workspace", "read_only": false}],
  "ports": [{"container_port": 8080, "host_port": 4101}]
}
```

`name` and `image` are required. The other fields are optional. `command` and `entrypoint` accept string arrays or null; omitted/null uses image defaults. Non-null arrays are passed to Docker using its configuration merge semantics (empty arrays can retain defaults). ENV is a string map; it is passed only to Docker. Mounts refer exclusively to volumes in this Job. Targets must be unique clean absolute paths other than `/`; `read_only` defaults to false. Managed mounts disable image copy-up. If an image declares a volume, its target must be explicitly mapped to a Job volume; otherwise create fails with 422 rather than creating anonymous volumes. No Docker socket/host paths can be selected as mount sources.

Images must already exist locally. Runner resolves the image to its immutable ID before creation and never pulls/builds/authenticates to a registry. It always sets restart policy `no` and disables automatic removal. Docker runtime status and exit code are observations, not Job status.

Ports are integers from 1 to 65535. Both host port and container port must be unique within the request. TCP only, always bound to `127.0.0.1`. Actor selects the exact host port; no automatic replacement or allowlist exists. Reservations are committed with the container registration before Docker create, remain through stopped/exited states and partial failures, and are released only after DELETE confirms the container absent. A conflicting reservation returns 409; a port occupied outside this database causes a safe Docker error, usually on start, with no alternate port selection.

No arbitrary Docker configuration is accepted: privileged, host binds, external networks, host network/PID, devices, added capabilities, file operations, exec, and restart policies are not API fields.

## Job response

Example immediately after successful creation:

```json
{
  "public_id": "019b0000-0000-7000-8000-000000000001",
  "status": "active",
  "created_at": "2026-12-16T13:00:00Z",
  "updated_at": "2026-12-16T13:00:01Z",
  "deleted_at": null,
  "network": {
    "kind": "network",
    "name": "network",
    "physical_name": "cr-019b0000-0000-7000-8000-000000000002",
    "docker_id": "docker-network-id",
    "deleted_at": null,
    "observation": "present"
  },
  "volumes": [{
    "kind": "volume",
    "name": "workspace",
    "physical_name": "cr-019b0000-0000-7000-8000-000000000003",
    "docker_id": "cr-019b0000-0000-7000-8000-000000000003",
    "deleted_at": null,
    "observation": "present"
  }],
  "containers": [],
  "discrepancies": []
}
```

Job statuses: `creating`, `active`, `deleting`, `deleted`. Container completion never changes them. Deleted Jobs retain their network, volume, and container metadata. `deleted_at` is set only after the first confirmed cleanup; initial partial cleanup retains `deleting` with null `deleted_at`. Repeating DELETE on a previously deleted Job retains its `deleted` status and original `deleted_at` even when a recheck fails or is interrupted. Ownership and absence checks still run, and explicit cleanup can remove reappeared owned resources. Retention age is measured from the first successful deletion, never from a later DELETE. Before purging history, retention freshly inspects registered resources and matching ownership-labelled inventory; any resource presence or inability to confirm absence defers purge.

All timestamps are UTC RFC 3339 with optional nanoseconds. Internal database IDs are never exposed. `docker_id` is omitted until known and retained for audit after deletion; Docker volume IDs equal their physical names. Resource observations:

| Observation | Meaning |
| --- | --- |
| `unknown` | Durable intent exists but no observation has been recorded yet |
| `present` | Resource found with matching labels and recorded identity |
| `missing` | Registered live resource not found in Docker |
| `unavailable` | Docker inspection failed; state is unknown |
| `ownership_mismatch` | Labels or recorded Docker identity differ |
| `deleted` | Resource has a deletion timestamp and is absent |
| `unexpected_present` | A resource marked deleted is present with matching ownership |

GET refreshes registered resource observations. It can succeed with `unavailable` or `missing` resources. Read `/health` and `discrepancies`; do not infer availability from HTTP 200 alone. Observations across resources are not an atomic Docker snapshot. `discrepancies` contains objects with `job_id`, `kind`, `physical_name`, and `reason`; the reason is the problematic observation or `unregistered`. Unregistered inventory findings are refreshed on startup and explicit Job cleanup. No automatic Docker mutation is performed during reconciliation.

## Container response

Containers in Job responses use the same structure as individual container endpoints:

```json
{
  "kind": "container",
  "name": "service",
  "physical_name": "cr-019b0000-0000-7000-8000-000000000004",
  "docker_id": "docker-container-id",
  "deleted_at": null,
  "observation": "present",
  "runtime": {"status": "running", "running": true, "exit_code": 0},
  "image": "example/service:local",
  "volumes": [{"name": "workspace", "target": "/workspace", "read_only": false}],
  "ports": [{"container_port": 8080, "host_port": 4101}],
  "created_at": "2026-12-16T13:01:00Z",
  "updated_at": "2026-12-16T13:01:01Z"
}
```

`runtime` is present only when a matching Docker container can be inspected. Status is passed from Docker (`created`, `running`, `exited`, etc.); treat it as an extensible string. Exit code is meaningful for exited containers. Runtime fields are not archived after deletion. `image` is Actor's original image reference, while Docker creation is pinned to the locally inspected ID. ENV, command, and entrypoint are never included. Ports/mounts remain in audit metadata after deletion.

## List Jobs

`GET /v1/jobs?status=active&limit=50&offset=0`

Only `status`, `limit`, and `offset` are supported. Status accepts the four Job states; omission includes history and partial operations. Limit defaults to 50, range 1–100. Offset defaults to 0, range 0–2147483647. Results are ordered by internal creation sequence descending, newest first. Offset pagination is not a stable snapshot if records are created or purged between requests.

```json
{
  "items": [],
  "limit": 50,
  "offset": 0,
  "has_more": false,
  "reconciliation_findings": []
}
```

`items` contains full Job responses. `has_more` indicates another page existed when IDs were selected. `reconciliation_findings` includes workspace-local inventory anomalies for this database instance, including resources whose Job no longer has a registration. It is not affected by the status filter.

## Logs

`GET /v1/jobs/:id/containers/:name/logs?tail=1000`

Only `tail` is supported: integer 1–10000, default 1000, interpreted by Docker. Both streams are requested without follow or timestamps, demultiplexed, and returned as JSON strings. Output is capped at 1 MiB combined; the final frame can be cut. JSON escapes may make the HTTP body larger than the raw byte cap. Invalid UTF-8 is replaced by JSON encoding; this is a text API, not a binary log transport. Stream interleaving is not preserved.

```json
{"stdout":"ready\n","stderr":"","truncated":false}
```

The read budget is 30 seconds; reading logs does not hold a mutation lock and does not prevent stop/delete. Concurrent deletion can make the read fail. After container deletion logs return 410 and are not archived. Container output is returned as printed, including any secrets an application logs.

## Health

```json
{"healthy":true,"sqlite":true,"docker":true}
```

SQLite ping and Docker Info must both succeed within a shared five-second budget. Docker must report a Linux Engine. Failure returns 503 with booleans identifying availability. No token or dependency error detail is returned.

## Errors and retry rules

```json
{
  "error": {
    "code": "conflict",
    "message": "The identifier, name, or host port is already reserved."
  }
}
```

| HTTP | Code | Meaning |
| --- | --- | --- |
| 400 | `invalid_request` | Invalid UUID/name/body/mount/port/query; oversized body also uses 400 |
| 401 | `unauthorized` | Missing/incorrect Bearer key |
| 404 | `not_found` | Unknown route or no retained registration |
| 405 | `method_not_allowed` | Unsupported method on a known v1 route |
| 409 | `conflict` | Duplicate public ID/container name, or reserved host port |
| 409 | `job_not_active` | Lifecycle/create requires active Job |
| 409 | `resource_missing` | Mutation needs a registered Docker resource which is absent |
| 409 | `ownership_mismatch` | Mutation refused due to ownership/identity mismatch |
| 409 | `unregistered_resources` | Cleanup found resources requiring operator inspection |
| 410 | `deleted` | Start/stop on an active Job, or logs, for a deleted container |
| 415 | `unsupported_media_type` | Create body is not application/json |
| 422 | `image_not_found` | Requested image is absent locally |
| 422 | `unmanaged_image_volume` | Image declares a target not explicitly mapped to a Job volume |
| 502 | `dependency_error` | Docker/SQLite operation failed; raw dependency error is suppressed |
| 502 | `cleanup_incomplete` | Resource still present after removal |
| 504 | `operation_interrupted` | Context deadline/cancellation interrupted an operation |
| 500 | `internal_error` | Unexpected handler failure |

The request budget is 120 seconds. Transport disconnection or a 5xx response does **not** imply no side effects. Durable registrations and reservations can exist after failed creates, including a missing local image. Actor should inspect GET Job and choose an explicit cleanup action. Repeating create always conflicts once registered. Repeat DELETE to continue cleanup. No recovery, rollback, recreation, or worker restart occurs automatically. Concurrent external Docker mutations are outside the API's synchronization guarantee; ownership/identity mismatches stop unsafe operations.
