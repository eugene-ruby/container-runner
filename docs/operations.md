# Installation and operations

## systemd

Build on Linux or cross-build with `make build`. Install the binary and create a restricted environment file with your secret management tool:

```sh
sudo install -m 0755 bin/container-runner /usr/local/bin/container-runner
sudo install -m 0644 deploy/container-runner.service /etc/systemd/system/container-runner.service
sudo install -m 0600 /dev/null /etc/container-runner.env
# Populate /etc/container-runner.env before starting (API_KEY is required).
sudo systemctl daemon-reload
sudo systemctl enable --now container-runner
sudo systemctl status container-runner
journalctl -u container-runner
```

Environment file template; substitute the API key with a real secret before use:

```ini
API_KEY=<managed-secret>
HTTP_PORT=8080
DATABASE_PATH=/var/lib/container-runner/runner.db
JOB_RETENTION_DAYS=30
LOG_LEVEL=info
```

The supplied service runs as root to access the local Docker socket and the fixed lock path. Docker socket access already grants effective host administration. If changing the user, provision both socket access and read/write access to the existing lock file without deleting or replacing it; preserve the fixed path across all instances. `/run/lock` must exist. `StateDirectory` provides the database directory, and `UMask=0077` protects newly created files. Custom database paths require adjusting systemd write permissions. ProtectSystem/ProtectHome restrictions apply to Runner, not Docker workers.

Docker transport is restricted to Unix sockets: leave `DOCKER_HOST` unset for `unix:///var/run/docker.sock`, or specify an absolute local socket URL such as `unix:///run/user/1000/docker.sock`. TCP (even loopback), HTTP(S), SSH, and URL authorities/credentials/query/fragment are rejected at startup without echoing their contents. TLS environment variables are ignored; `DOCKER_API_VERSION` can pin the API version. A forwarded remote Engine behind a local socket is unsupported.

The lock is acquired before migrations and Docker startup checks and held until shutdown. Startup fails nonzero for invalid configuration, lock conflict, inaccessible SQLite, unavailable/non-Linux Docker, failed reconciliation, or HTTP bind failure. Failed startup does not delete resources. systemd may retry the **Runner process**; it never restarts worker containers. During shutdown, HTTP contexts are cancelled and the server drains for up to 20 seconds. Interrupted operations can leave partial state for explicit cleanup.

## HTTPS and IP restrictions

[The Nginx example](../deploy/nginx.conf.example) illustrates proxying to loopback. Provision certificates and replace domain/IP placeholders independently. Do not expose Runner's HTTP port directly. Set reverse-proxy timeouts above the 120-second request budget, preserve Authorization, and avoid request-body or token logging. `/health` is unauthenticated locally; apply external proxy restrictions to it too.

Container ports also bind exclusively to the Engine host's loopback. Route selected services externally through independently managed proxies if needed. Runner provides no public URL, TLS, domain, proxy configuration, or port allocation pool.

## Recovery and cleanup

1. Inspect GET Job and its resources after any interrupted or failed mutation. A create error may already have created Docker resources and reserved ports.
2. Do not repeat create to recover it: existing public IDs/names always return 409. Use DELETE container or DELETE Job, then create a new logical name or Job UUID as appropriate.
3. Repeat DELETE after a partial cleanup failure. Ports remain reserved until the owning container is confirmed absent; stopped/exited containers retain them. If a port is occupied by a non-Runner process, Docker start fails and Runner never substitutes another port.
4. Investigate ownership mismatches and unregistered findings manually. Runner refuses to delete resources without matching SQLite registration and Docker labels. Do not change labels to force cleanup without verifying ownership independently.
5. Back up the database together with its WAL using SQLite's backup facilities, or stop Runner before copying it. Keep the instance UUID with the database. Do not delete the database to recover a failure: a new database will not own existing Docker resources. Do not run two instances or restore a live database in place.

A Job is deleted only after complete confirmed cleanup. A repeated DELETE keeps the initial successful `deleted_at` and `deleted` status even if a later check fails or is interrupted; it still verifies ownership and confirmed absence. Historical metadata is eligible for purge at startup and hourly after `JOB_RETENTION_DAYS`, measured from that original date. Before each purge Runner freshly checks all registered resources and ownership-labelled inventory under the Job lock. It keeps history when resources remain, ownership differs, Docker is unavailable, or inspection is interrupted; dependency errors end the pass for later retry. Partial cleanup is never subject to retention. Retention only reads Docker and does not repair or remove resources. Avoid out-of-band Docker changes during retention: Docker checks and SQLite commit cannot form one atomic transaction. Docker logs disappear with container removal and are not retained by Runner.

Runner does not persist or return container ENV values. Docker operators can still inspect ENV. Commands/entrypoints are also excluded from audit metadata. Images and logical names are persisted; do not put credentials in these fields. Container stdout/stderr can contain secrets and is returned without redaction. Secure access to the API, Docker data root/logging drivers, backups, SQLite files, and journal. Controlled images and trusted Actors are required; there are no CPU/RAM limits in this MVP.
