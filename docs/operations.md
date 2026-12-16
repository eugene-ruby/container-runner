# Installation and operations

This guide installs Runner on **Debian 13**, with a local Docker Engine already running. Example values `runner.example.com` and `192.0.2.10` are placeholders: substitute a domain you control and the public IP of the trusted API client (Actor/Core). Do not use the example IP in production.

## 1. Prerequisites and build

Docker Engine must already be installed and accessible on this host. The server needs a DNS A/AAAA record pointing the chosen hostname to it; TCP ports **80** (Let's Encrypt HTTP-01) and **443** (HTTPS) must be reachable. Runner's port **8080 must not be exposed publicly**.

From a new Debian 13 installation:

```sh
sudo apt update
sudo apt install -y git make golang-go ca-certificates openssl curl nginx certbot python3-certbot-nginx

cd ~
git clone https://github.com/eugene-ruby/container-runner.git
cd container-runner
go env GOTOOLCHAIN
make build
```

`go.mod` requires Go 1.27.4. With `GOTOOLCHAIN=auto`, the packaged Go can download the required toolchain on the first build. Internet access is needed for the toolchain and module downloads. Use `go env -w GOTOOLCHAIN=auto` if automatic selection was disabled.

If you have already cloned and built the project, skip the clone/build steps. Confirm the local Docker daemon is available with `docker info` before starting Runner.

## 2. Install Runner and generate API_KEY

Install the native binary and bundled systemd unit:

```sh
sudo install -m 0755 bin/container-runner /usr/local/bin/container-runner
sudo install -m 0644 deploy/container-runner.service /etc/systemd/system/container-runner.service
sudo install -m 0600 /dev/null /etc/container-runner.env
```

Generate a 256-bit random Bearer token using OpenSSL and write a root-only environment file. Do not copy a sample token, put it into Git, print it in logs, or include it in shell command arguments:

```sh
API_KEY="$(openssl rand -hex 32)"
printf 'API_KEY=%s\nHTTP_PORT=8080\nDATABASE_PATH=/var/lib/container-runner/runner.db\nJOB_RETENTION_DAYS=30\nLOG_LEVEL=info\n' "$API_KEY" | sudo tee /etc/container-runner.env > /dev/null
unset API_KEY
sudo chmod 600 /etc/container-runner.env
sudo chown root:root /etc/container-runner.env
```

The generated value must also be securely supplied to the trusted caller that will send `Authorization: Bearer <token>`. The environment file is private; avoid `cat` or `systemctl show` output containing secrets in shared terminals/logs. If you rerun these commands, **you rotate the key** and must update the caller at the same time. For a manually managed secret, keep the same `API_KEY=...` line in `/etc/container-runner.env`.

Start and verify the loopback service before configuring any external access:

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now container-runner
sudo systemctl --no-pager status container-runner
curl --fail-with-body http://127.0.0.1:8080/health
```

The supplied service runs as root to access the local Docker socket and fixed lock path. Docker socket access grants effective host administration. `StateDirectory` provisions `/var/lib/container-runner`; `UMask=0077` protects newly created files. Custom database paths require adjusting systemd write permissions. If changing the service user, arrange Docker socket and lock-file access without removing or replacing the lock file; `/run/lock` must exist. `ProtectSystem` and `ProtectHome` restrict Runner itself, not Docker workers.

Docker transport is restricted to local Unix sockets. Leave `DOCKER_HOST` unset for `unix:///var/run/docker.sock`, or specify an absolute local socket URL such as `unix:///run/user/1000/docker.sock`. TCP, HTTP(S), SSH and forwarded remote Engines are unsupported. `DOCKER_API_VERSION` can pin the API version.

Runner acquires `/run/lock/container-runner.lock` before migrations and Docker startup checks. Startup fails nonzero on invalid configuration, a lock conflict, inaccessible SQLite, unavailable Docker, reconciliation failure, or bind failure. Failed startup does not delete Docker resources. systemd may restart the **Runner process**, but not worker containers. Shutdown cancels HTTP contexts and drains for up to 20 seconds; interrupted operations may require explicit cleanup.

## 3. Bootstrap Nginx on HTTP (port 80)

Before requesting a certificate, make sure `runner.example.com` resolves to the VPS and that port 80 is reachable from Let's Encrypt. If Nginx is already running with other sites, **do not remove or replace their configs**. Install it only if absent (`sudo apt install -y nginx`) and reuse the existing service.

Create an HTTP-only virtual host. It intentionally does **not** proxy requests to Runner or expose its API in plaintext. Certbot's Nginx authenticator will temporarily serve its ACME HTTP-01 challenge.

```sh
sudo tee /etc/nginx/sites-available/container-runner.conf > /dev/null <<'NGINX'
server {
    listen 80;
    server_name runner.example.com; # Replace with your DNS hostname

    location / {
        return 404;
    }
}
NGINX

# Edit runner.example.com to your real hostname:
sudo nano /etc/nginx/sites-available/container-runner.conf
sudo ln -s /etc/nginx/sites-available/container-runner.conf /etc/nginx/sites-enabled/container-runner.conf
sudo nginx -t
sudo systemctl enable --now nginx
sudo systemctl reload nginx
```

If the site is already enabled, skip the symlink creation. Ensure there is no conflicting `server_name` in another enabled site. If `nginx -t` fails, correct the configuration before attempting to reload.

## 4. Obtain an HTTPS certificate with Certbot

The following command uses Nginx to complete the HTTP-01 challenge, but does **not** install a final proxy configuration automatically:

```sh
sudo certbot certonly --nginx -d runner.example.com
```

Replace the example domain. Follow the prompts for an ACME contact email and terms. A successful issuance creates:

```text
/etc/letsencrypt/live/runner.example.com/fullchain.pem
/etc/letsencrypt/live/runner.example.com/privkey.pem
```

Do not move to the HTTPS configuration until those files exist. The HTTP vhost continues to deny ordinary requests during this stage.

## 5. Enable HTTPS and restrict access by trusted IP

Replace the same Nginx file with the final configuration **after** the certificate has been issued. Substitute the domain in `server_name`, the two certificate paths, and `192.0.2.10` with the **actual public IP address of the trusted Actor/Core**. For several callers add one `allow IP;` line per approved address, before `deny all;`. Use CIDR only if the entire range is trusted.

```nginx
server {
    listen 80;
    server_name runner.example.com;

    # HTTP remains available for ACME renewals; never proxy the API over HTTP.
    location / {
        return 301 https://$host$request_uri;
    }
}

server {
    listen 443 ssl;
    server_name runner.example.com;

    ssl_certificate /etc/letsencrypt/live/runner.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/runner.example.com/privkey.pem;

    # Allow only trusted callers to use the Runner API, including /health.
    allow 192.0.2.10;
    deny all;

    client_max_body_size 1m;

    location / {
        proxy_pass http://127.0.0.1:8080;
        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header Authorization $http_authorization;
        proxy_read_timeout 135s;
        proxy_send_timeout 135s;
    }
}
```

Save this configuration to `/etc/nginx/sites-available/container-runner.conf`, then validate and reload:

```sh
sudo nginx -t
sudo systemctl reload nginx
```

The allowlist applies to the **direct TCP peer address seen by Nginx**, not the `X-Forwarded-For` header. If Nginx is behind another proxy/CDN, do not trust forwarded addresses without explicitly configuring a trusted real-IP chain; the example assumes the trusted caller connects directly to this VPS. Keep port 8080 bound to loopback and blocked from external access. Limit port 443 at the host firewall as an additional defense when practical.

Runner's HTTP request budget is 120 seconds; the proxy read/send timeouts above exceed that budget. Avoid request-body logging or logging `Authorization` headers. The unauthenticated `/health` route is also subject to the IP allowlist.

## 6. Verify access and certificate renewal

From the VPS:

```sh
curl --fail-with-body http://127.0.0.1:8080/health
sudo nginx -t
sudo certbot renew --dry-run
```

From an **allowed remote IP**, verify `https://runner.example.com/health` succeeds using a publicly trusted certificate. A protected `/v1` endpoint must reject requests without a Bearer token (HTTP 401). Use the generated token via a secure credential store in the actual Actor/Core client; do not paste it into shared terminals.

From a **non-allowlisted IP**, the HTTPS endpoint should return HTTP **403** for both `/health` and `/v1`. The port-80 site may redirect to HTTPS, but must never forward API traffic to Runner.

Check renewal scheduling using `systemctl list-timers | grep certbot` (where applicable). Keep TCP 80 reachable for future HTTP-01 validations. Check the behavior again after any changes to Nginx, DNS, IP allowlists or certificates.

Container ports created by Runner also bind only to the Docker Engine host's loopback. Publishing selected worker services externally requires separate, deliberate reverse-proxy configuration. Runner does not manage public URLs, domains, certificates, or external port allocation.

## 7. Updating and troubleshooting

To update an existing checkout and installed service, coordinate downtime if Jobs are active:

```sh
cd ~/container-runner
git pull --ff-only
make build
sudo systemctl stop container-runner
sudo install -m 0755 bin/container-runner /usr/local/bin/container-runner
sudo systemctl start container-runner
sudo systemctl --no-pager status container-runner
```

Do not overwrite `/etc/container-runner.env` during updates. Inspect service errors with `sudo journalctl -u container-runner -n 100 --no-pager`. Back up SQLite before upgrades that may migrate the schema.

## Recovery and cleanup

1. Inspect GET Job and its resources after any interrupted or failed mutation. A create error may already have created Docker resources and reserved ports.
2. Do not repeat create to recover it: existing public IDs/names always return 409. Use DELETE container or DELETE Job, then create a new logical name or Job UUID as appropriate.
3. Repeat DELETE after a partial cleanup failure. Ports remain reserved until the owning container is confirmed absent; stopped/exited containers retain them. If a port is occupied by a non-Runner process, Docker start fails and Runner never substitutes another port.
4. Investigate ownership mismatches and unregistered findings manually. Runner refuses to delete resources without matching SQLite registration and Docker labels. Do not change labels to force cleanup without verifying ownership independently.
5. Back up the database together with its WAL using SQLite's backup facilities, or stop Runner before copying it. Keep the instance UUID with the database. Do not delete the database to recover a failure: a new database will not own existing Docker resources. Do not run two instances or restore a live database in place.

A Job is deleted only after complete confirmed cleanup. A repeated DELETE keeps the initial successful `deleted_at` and `deleted` status even if a later check fails or is interrupted; it still verifies ownership and confirmed absence. Historical metadata is eligible for purge at startup and hourly after `JOB_RETENTION_DAYS`, measured from that original date. Before each purge Runner freshly checks all registered resources and ownership-labelled inventory under the Job lock. It keeps history when resources remain, ownership differs, Docker is unavailable, or inspection is interrupted; dependency errors end the pass for later retry. Partial cleanup is never subject to retention. Retention only reads Docker and does not repair or remove resources. Avoid out-of-band Docker changes during retention: Docker checks and SQLite commit cannot form one atomic transaction. Docker logs disappear with container removal and are not retained by Runner.

Runner does not persist or return container ENV values. Docker operators can still inspect ENV. Commands/entrypoints are also excluded from audit metadata. Images and logical names are persisted; do not put credentials in these fields. Container stdout/stderr can contain secrets and is returned without redaction. Secure access to the API, Docker data root/logging drivers, backups, SQLite files, and journal. Controlled images and trusted Actors are required; there are no CPU/RAM limits in this MVP.
