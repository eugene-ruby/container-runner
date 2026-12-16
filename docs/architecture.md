# Architecture

`cmd/container-runner` owns startup, the host lock, graceful shutdown, and hourly metadata retention. `internal/runner` contains configuration, HTTP handlers, the service layer, the Docker adapter, SQLite persistence, and tests. The production executable only runs on Linux. No additional runtime service is required beyond Docker.

## Libraries and storage

The split `github.com/moby/moby/client` and `github.com/moby/moby/api` modules provide the Docker SDK; API negotiation is enabled unless the operator pins a version. `modernc.org/sqlite` provides a pure Go SQLite driver. `github.com/google/uuid` validates and generates UUIDs; `golang.org/x/sys/unix` provides flock. Versions are pinned in `go.mod` and `go.sum`.

SQLite uses WAL, FULL synchronous durability, foreign keys, a five-second busy timeout, and one pooled connection. Short database transactions serialize registration and reservations; no transaction spans a Docker call. Different Jobs can make Docker calls concurrently. A reference-counted keyed mutex serializes mutations and metadata snapshots for a canonical Job UUID; completed keys are removed from memory.

Schema migration 1 is transactional and repeatable, recorded in `schema_migrations`. Future schema changes must use explicit versioned migrations. Existing files are never replaced. Newly created database files use mode 0600; their parent directory is created with mode 0700. Existing directory/file permissions remain the operator's responsibility.

Tables:

- `metadata`: durable database instance UUID. Ownership includes this value, so a new database never adopts resources from an old one.
- `jobs`: INTEGER primary key; UNIQUE UUID `public_id`; status/timestamps; preallocated network physical name; confirmed network ID and last observation.
- `volumes`, `containers`: INTEGER keys/FKs, UNIQUE `(job_id,name)` and physical names, observed Docker IDs, observation, deletion timestamps. Containers also keep image, managed mount declarations, port declarations, and creation/update timestamps. No ENV values, commands, entrypoints, API keys, or payload fingerprints.
- `port_allocations`: `host_port` primary key with owning container FK and TCP container port. Removed only after explicit cleanup confirms absence. The container's audit JSON retains the original declaration.
- `findings`: instance-labelled Docker resources without a matching durable registration, including unknown Job UUIDs. These are exposed to the Actor and require operator inspection.

Logical names are scoped to a Job and never reused within its retained history. Physical names are `cr-<random UUID>`, unrelated to logical names. Docker labels use the `io.container-runner.` prefix with `instance`, `job`, `kind`, and `name` keys. Operations verify all four labels and, when known, the recorded Docker ID before mutation. Volumes have a Docker name rather than a separate immutable Docker ID.

## Durable intent and failures

Before any resource creation, Runner commits its physical name, ownership association, and metadata. Before container creation, it commits all host port reservations atomically with the container registration. Only then does it contact Docker. It inspects returned resources before recording confirmation. Images are inspected locally and pinned to the returned image ID for creation.

A timeout, process crash, or ambiguous Docker failure leaves the registration intact. Physical names allow later inspection even if the Docker response or database confirmation was lost. Failed creates are not retried automatically: repeating a public ID or container name returns 409. Actor inspects the Job and explicitly deletes it or its partial container. A missing image can therefore leave a registered missing container and reserved ports until DELETE; this is intentional.

Job states are `creating → active → deleting → deleted`. A failure leaves `creating` or `deleting`; no synthetic failed state or automatic rollback exists. Container runtime state and exit code come from Docker. Container exit never changes Job status. A registered resource can be `missing`, `unavailable`, or have an `ownership_mismatch`; the API preserves the registration and shows the discrepancy.

DELETE Job stops/removes owned containers (Docker force removal), then removes volumes, then the network. A stage failure preserves the Job as `deleting`; a retry continues by treating missing resources as already removed. Independent containers/volumes in a stage are attempted even if another fails; later stages wait for the preceding stage to succeed. Every removal is followed by inspection confirming absence before metadata is marked deleted or reservations are released. No foreign or unregistered resource is removed. Remaining unregistered instance-labelled resources prevent a Job being marked deleted.

On startup Runner migrates SQLite, checks Docker, inventories resources carrying its instance label, and refreshes registered resource observations. This reconciliation only reads Docker; it can update SQLite observations and findings. GET refreshes the selected Job's registered resources; unregistered-resource findings reflect the last startup/explicit Job cleanup inventory. GET may return 200 with `unavailable` observations when Docker is down. `/health` then returns 503. Each resource inspection is a point-in-time observation, not an atomic Docker snapshot.

Deleted Jobs and containers remain readable during retention. Container logs are not archived. At startup and hourly, retention removes only metadata of successfully deleted Jobs older than the configured period, under the same Job lock and with a repeated status/cutoff check in SQL. It never cleans up Docker resources, active Jobs, or partially deleted Jobs. After retention, a public ID can be registered again and old DELETE requests return 404.
