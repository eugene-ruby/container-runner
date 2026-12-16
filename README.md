# Container Runner

A native Linux service exposing a small, synchronous HTTP API over the local Docker Engine. Written in Go with the Docker SDK and SQLite; licensed under MIT.

An **Actor** chooses local images, commands, entrypoints, environment variables, port numbers, execution order, and recovery steps. Runner manages resource ownership, observations, logs, and explicit cleanup. It has no application, Git, LLM, or workflow integration.

A **Job** owns one standard bridge network, a fixed set of named managed volumes, and dynamically created containers. Job lifetime is independent of container execution. A successful create does not start a container; start does not wait for readiness or exit. Restart policy is always `no`.

## Build and install

Requirements: native Linux, Go matching `go.mod`, a Linux Docker Engine with a compatible API (tested with Engine 29.2.1 / API 1.53), and local images prepared by the operator. SQLite is embedded; no external database or CGO is required. Runner never pulls or builds worker images.

On a **Debian 13** host with Docker Engine already installed:

```sh
sudo apt update
sudo apt install -y git make golang-go ca-certificates

cd ~
git clone https://github.com/eugene-ruby/container-runner.git
cd container-runner

go version
go env GOTOOLCHAIN
make build
ls -lh bin/container-runner
```

The version required by `go.mod` is Go **1.27.4**. Debian's `golang-go` may be older; with `GOTOOLCHAIN=auto`, Go downloads the matching toolchain during the first build. Network access is required for the initial toolchain/module downloads. If automatic toolchain selection was disabled, use `go env -w GOTOOLCHAIN=auto`.

**The build does not install or start the service.** Follow the [Debian 13 installation and operations guide](docs/operations.md) for the systemd unit, secure `API_KEY` generation, and the complete HTTP → Certbot → HTTPS setup with a trusted-IP allowlist. Runner listens only on `127.0.0.1` and must not be exposed directly.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `API_KEY` | required | Exact Bearer token for every `/v1` request |
| `HTTP_PORT` | `8080` | Loopback HTTP port, 1–65535 |
| `DATABASE_PATH` | `/var/lib/container-runner/runner.db` | SQLite database file |
| `JOB_RETENTION_DAYS` | `30` | Days to retain successfully deleted Jobs; 1–36500 |
| `LOG_LEVEL` | `info` | `debug`, `info`, `warn`, `error` (slog syntax also accepted) |

Docker connects only through a local Unix socket. `DOCKER_HOST` defaults to `unix:///var/run/docker.sock`; an override must use `unix:///absolute/path.sock` without an authority, credentials, query, or fragment. TCP endpoints (including loopback), HTTP(S), SSH, and other transports are rejected at startup with a safe configuration error. `DOCKER_API_VERSION` remains supported; TLS-specific environment variables are not read for Unix sockets. Docker CLI contexts are not automatically read. The socket must belong to the local Engine; forwarding a remote Engine through a local socket is unsupported. Protect the environment file; Runner does not store its API key in SQLite.

One process holds `/run/lock/container-runner.lock` with exclusive nonblocking `flock`, acquired before opening SQLite or contacting Docker. A second process exits nonzero even with another port or database. Do not remove or replace this file while Runner is running.

## Example

The image `example/tools:local` must already exist and support the illustrated command. Supply the actual token through `API_KEY`; examples do not contain credentials.

```sh
export RUNNER_URL=http://127.0.0.1:8080
export JOB_ID=019b0000-0000-7000-8000-000000000001
curl --fail-with-body "$RUNNER_URL/health"
curl --fail-with-body -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' -d "{\"public_id\":\"$JOB_ID\",\"volumes\":[{\"name\":\"workspace\"}]}" \
  "$RUNNER_URL/v1/jobs"
curl --fail-with-body -H "Authorization: Bearer $API_KEY" \
  -H 'Content-Type: application/json' \
  -d '{"name":"tools","image":"example/tools:local","command":["prepare"],"volumes":[{"name":"workspace","target":"/workspace","read_only":false}]}' \
  "$RUNNER_URL/v1/jobs/$JOB_ID/containers"
curl --fail-with-body -X POST -H "Authorization: Bearer $API_KEY" \
  "$RUNNER_URL/v1/jobs/$JOB_ID/containers/tools/start"
curl --fail-with-body -H "Authorization: Bearer $API_KEY" \
  "$RUNNER_URL/v1/jobs/$JOB_ID/containers/tools"
curl --fail-with-body -X DELETE -H "Authorization: Bearer $API_KEY" \
  "$RUNNER_URL/v1/jobs/$JOB_ID"
```

Repeated DELETE preserves the original successful deletion timestamp, including when a later check fails or is interrupted. Retention uses that original date and freshly verifies both registered resources and matching ownership-labelled inventory before purging history. It defers purge if resources remain or Docker state cannot be confirmed.

The [HTTP contract](docs/api.md) defines requests, responses, errors, pagination, and log limits. See [architecture](docs/architecture.md) for persistence and crash handling.

## Boundaries

- TCP publishing binds only to `127.0.0.1`; Actor supplies each host port. No port selection, allowlist, public URLs, or proxy management.
- No privileged containers, host bind mounts, Docker socket mounts, host network/PID, devices, added capabilities, or external networks. Images declaring volumes must map each of those targets explicitly to Job volumes, preventing anonymous volumes. Managed mounts disable image-to-volume copy-up.
- No CPU/RAM limits in this MVP. Use trusted Actors and controlled images; processes can exhaust host resources.
- No file upload, volume editing, arbitrary exec, registry authentication, pull/build, asynchronous operation queue, callbacks, or automatic Docker recovery/rollback.
- Container ENV values, command, and entrypoint are not persisted in SQLite or returned by the API. ENV **is visible through Docker inspect** to anyone with Docker access. The API returns container logs verbatim; applications can print secrets into them. Runner cannot guarantee log redaction.
- Docker socket access is effectively host administrator access. Bearer authentication does not sandbox an untrusted Actor or image. Keep the API private and protect the database, socket, and host.

## Development and verification

```sh
make test
make check                 # vet and race tests
make integration           # builds neutral local scratch images, runs real Docker tests
make native-test           # optional isolated Linux process/lock test through Docker
```

On macOS development with a Linux Docker VM, set `DOCKER_HOST` to the context's Unix socket before running integration tests. Libraries and tests run on macOS, but the service executable requires native Linux. Published ports are on the Engine host loopback, which may differ from the developer's loopback.

Integration tests create UUID-labelled resources in separate temporary databases and clean up their own resources. The optional native process test mounts the Docker socket into a test harness, runs two service processes with different ports/databases, checks the fixed singleton lock and actual HTTP loopback bind, then verifies lock release on shutdown. This harness is separate from the constrained worker containers created by Runner. They cover shared volumes, commands, exit codes/logs, real loopback TCP publishing, external port conflicts, stop/start, passive reconciliation after restart, missing resources, ownership isolation, cleanup, and audit history. Unit tests cover injected partial failures, concurrent reservations and lifecycle operations, auth/validation, safe errors, retention, migrations, and process locks. CI runs build, vet, unit/race, and Docker integration checks.
