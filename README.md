# Homelab Mapper

A lightweight, secure, and modern tool to automatically map and monitor the hosts and deployed Docker apps in your homelab.

**Disclaimer:** This project was built with the help of AI and is not intended for professional deployment.

<figure>
  <img src="./pictures/dashboard.png" alt="Grid view of hosts and their containers" />
  <figcaption>Dashboard view of hosts.</figcaption>
</figure>

<figure>
  <img src="./pictures/diagram-view.png" alt="Topology diagram: server, hosts, containers" />
  <figcaption>Diagram showing visual of containers deployed on each host.</figcaption>
</figure>

<figure>
  <img src="./pictures/container-details.png" alt="Container inspector dialog" />
  <figcaption>Clicking on a container provides its detail via a popup.</figcaption>
</figure>

## Features

- Dashboard of all your hosts with CPU, memory, disk, and uptime metrics, plus
  each agent's hostname and OS.
- Visual map of the Docker containers running on each host.
- Container details, including image, state, ports, and resource usage.
- Pull-based collection: agents listen over HTTPS, the server polls them.
- Certificate pinning (trust on first use) plus token authentication between server and agents.
- Optional HTTP Basic auth for the UI, host-header validation, login throttling,
  and security headers.
- Single Go binary per component, SQLite storage, no external dependencies.
- Multi-arch images for `linux/amd64` and `linux/arm64`.

## Architecture

Homelab Mapper consists of two components:

1. **Agent** (`/agent`): a Go binary that runs on each homelab host. It collects
   system metrics (CPU, RAM, disk, uptime), asks the local Docker socket for the
   running containers, and serves that data over HTTPS with a bearer token.
2. **Server** (`/server`): a Go backend with an embedded SQLite database. It
   periodically polls every configured agent and serves the web dashboard.

The model is **pull-based**: agents never connect to the server. The server polls
each agent's `https://<host>:8443/metrics` endpoint, so agents do not need
outbound access and only the server needs to reach port 8443 on each host.

### TLS and certificate pinning

The agent generates a **self-signed certificate** on first startup and serves
HTTPS with it. The server does not trust the system CA store for agents; instead
it uses **trust on first use (TOFU) pinning**:

- On the first successful poll, the server pins the SHA-256 fingerprint of the
  certificate the agent presented.
- Each host card shows a **Verified** badge while the agent presents the
  pinned certificate, and **Unverified** before the first successful poll or
  after the certificate changed. Click it, or choose **Show fingerprint** in
  the card's `⋯` menu, to see the full pinned fingerprint (with a copy button)
  and compare it with the one the agent logs on startup (`docker logs <agent>`).
- If a later poll presents a different certificate, the host is marked
  **Cert changed** and the UI shows both the pinned and the newly presented
  fingerprint. Polling continues, but the host's data is not updated.
- Compare the new fingerprint with the one in the agent's startup log, then
  click **Trust cert**. The server pins exactly the fingerprint shown and data
  collection resumes.

The agent's certificate lives in `CERT_DIR` (mounted from `./certs` in the
compose files), so it survives container restarts and the pinned fingerprint
stays valid.

## Quick start

The combined `docker-compose.yml` runs the server and an agent on one machine.
It has no default agent token, so create a `.env` file first:

```bash
echo "AUTH_TOKEN=$(openssl rand -hex 32)" > .env
docker compose up -d
```

Then open <http://localhost:8080> and add the local agent:

- **Name**: anything, e.g. `Local agent`
- **URL**: `https://agent:8443`
- **API token**: the value in `.env` (`grep AUTH_TOKEN .env`)

The server stores the agent token as plaintext (it needs it to poll the agent),
so protect the data volume.

Images are published as `:edge` from every push to `main` and as `:latest` from
the first `v*` release. The compose files use `:latest`. Until the first release
is tagged, switch them to `:edge`:

```bash
sed -i 's/:latest/:edge/g' docker-compose*.yml
```

## Production deployment

### 1. Server

On your management node, copy `docker-compose.server.yml` and start it:

```bash
docker compose -f docker-compose.server.yml up -d
```

The dashboard is served at `http://<server-ip>:8080`.

The compose file uses the named volume `mapper_data` for `/data`. Named volumes
inherit the image's uid 65532 ownership, so they just work on a fresh install.
If you prefer a bind mount (`- ./data:/data`), create the directory and give it
to that uid first:

```bash
mkdir -p data
sudo chown -R 65532:65532 data
```

Authentication is **off by default** (`AUTH_ENABLED=false`). On a trusted LAN
that is fine. To require a login, set `AUTH_ENABLED=true` and set
`ADMIN_PASSWORD`; the server refuses to start with auth enabled and no password.
See the configuration table below.

The server container is hardened: the root filesystem is read-only (only the
`/data` volume is writable), all Linux capabilities are dropped, and
`no-new-privileges` is set. The image has a `HEALTHCHECK`
(`/server healthcheck`).

### 2. Agents

On every host you want to monitor, copy `docker-compose.agent.yml` and set a
token (either in a `.env` file next to the compose file, or in the shell):

```bash
echo "AUTH_TOKEN=$(openssl rand -hex 32)" > .env
docker compose -f docker-compose.agent.yml up -d
```

The compose file interpolates `AUTH_TOKEN` with `:?`, so it refuses to start if
the variable is unset. Tokens must be at least 16 printable ASCII characters
with no spaces, and obvious placeholders such as `change-me` are rejected. Use a
different token per host if you like; the server stores the token you enter for
each host.

The agent image runs as **root**, because it needs the Docker socket. It creates
its certificate in `./certs`, so no `chown` is required as long as Docker
creates that directory itself (it does, owned by root). If you `mkdir` it as
your own user first, give it to root: `sudo chown -R 0:0 certs` — the container
drops all capabilities, so root inside it cannot write to a directory owned by
another user. The image has a `HEALTHCHECK` (`/agent healthcheck`).

The container is hardened: the root filesystem is read-only (`/certs` is the
only writable volume), all Linux capabilities are dropped, and
`no-new-privileges` is set. Root is only needed to open the mounted Docker
socket.

### 3. Link them up

In the server UI, click **+ Add Host** and enter:

- **Name**: a label for the host
- **URL**: `https://<agent-ip>:8443`
- **API token**: the `AUTH_TOKEN` you set on that agent

The server starts polling the agent and the host appears on the dashboard. On
the first successful poll, compare the certificate fingerprint shown in the UI
with the one logged by the agent at startup. Host URLs are normalised before
they are compared — the scheme and hostname are lowercased and a trailing slash
is ignored — so adding a different spelling of an existing URL returns HTTP 409.
There is no edit function: to change a host's URL or token, remove the host and
add it again.

### Configuration

#### Server

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port for the web UI and API. |
| `DB_PATH` | `data.db` | Path to the SQLite database. In the compose files: `/data/data.db`. |
| `AUTH_ENABLED` | `false` | Set to `true` to require HTTP Basic auth. When enabled, `ADMIN_PASSWORD` must be set or the server refuses to start. |
| `ADMIN_USER` | `admin` | Basic auth username for the UI. |
| `ADMIN_PASSWORD` | *(empty)* | Basic auth password. Required when `AUTH_ENABLED=true`. |
| `ALLOWED_HOSTS` | *(empty)* | Comma-separated hostnames the UI is reached at, e.g. `mapper.lan,192.168.1.10`. Entries are normalised (a port, square brackets and a trailing dot are ignored), so `mapper.lan`, `mapper.lan:8080`, `192.168.1.10`, `::1`, and `[::1]:8080` all match. Requests with any other `Host` header get HTTP 421, which protects against DNS rebinding. Recommended especially with auth off. Empty allows any host. |

Failed logins are throttled per client IP: 10 failed attempts within 5 minutes
block further logins for the rest of the window (HTTP 429, with `Retry-After`).
Only requests that actually carry credentials count as failures, and failures
expire after the 5-minute window; a successful login does not reset the count.
IPv6 clients are grouped by their `/64` prefix. The key is the address of the
connecting socket, so **behind a reverse proxy all users share one bucket** (and
one user's failed attempts can lock everyone out for up to 5 minutes). Because of
that shared bucket, a strong password matters more than the throttle.
Cross-origin request protection and security headers are always on.

The server container runs as **uid 65532**. Use the named volume (recommended),
or `chown` a bind-mounted `./data` directory to that uid as shown above.

#### Agent

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8443` | HTTPS port the agent serves on. |
| `AUTH_TOKEN` | *(none)* | **Required.** Bearer token the server must present. At least 16 printable ASCII characters with no spaces; placeholders like `change-me` are rejected. Generate with `openssl rand -hex 32`. |
| `CERT_DIR` | `/certs` | Directory where the self-signed certificate and key are stored and persisted. |
| `HOST_ETC` | *(empty)* | Directory containing the host's `hostname` and `os-release` files, used for the hostname and OS/distribution shown in the UI. When unset, the agent reports the hostname and OS visible inside its own container; the scratch image has neither `/etc/hostname` nor `/etc/os-release` of its own, so those fields would be blank. The compose files mount `/etc/hostname` and `/etc/os-release` from the host at `/host/etc/hostname` and `/host/etc/os-release` and set `HOST_ETC=/host/etc`, which is what makes the dashboard show the real host name and distro. |
| `DISK_PATH` | `/` | Filesystem path whose disk usage is reported. Use `/hostfs` when the host root is mounted there. |
| `AGENT_BIND_IP` | `0.0.0.0` | *Compose-level variable, not passed to the container.* Host address the agent's port is published on. On a VPS with Tailscale, set it to the host's Tailscale IP (`tailscale ip -4`) so the agent is reachable only over the tailnet; the default publishes on every interface, which is fine on a trusted LAN. |
| `AGENT_PORT` | `8443` | *Compose-level variable, not passed to the container.* Port the agent is published on, on the host. The container itself always listens on `8443`, so change this only if that host port is already taken. |

## Agents on a VPS / server behind NAT (Tailscale)

The server only makes **outbound** connections to agents, so it can sit behind
NAT or on a dynamic home connection with nothing forwarded. What it needs is a
route to port 8443 on every agent: it dials `https://<agent>:8443/metrics`.
An agent on a public VPS therefore has to be reachable from wherever the server
runs. Tailscale provides that route privately, so you can monitor a VPS without
publishing 8443 on it and without exposing the agent to the internet.

Run Tailscale on the **hosts** that run the containers:

- **On the VPS (agent):** join the tailnet and bind the agent's published port
  to the host's Tailscale IP, so it listens on the tailnet only.
- **On the home server:** join the same tailnet. Nothing in the server compose
  file changes; the server reaches the agent by its Tailscale name or address.

MagicDNS is convenient here, and the steps below use it, but a `100.x` address
works everywhere. If MagicDNS is off, or the server container cannot resolve
`*.ts.net` names, use the agent's Tailscale IP in the host URL instead.

### On the VPS (agent host)

Install Tailscale on the host and log it in:

```bash
curl -fsSL https://tailscale.com/install.sh | sh
sudo tailscale up
```

Tag the node `tag:homelab-agent` if you plan to use the ACL below. Define the
tag under `tagOwners` in the ACL **first** (see
[Restrict access with an ACL](#restrict-access-with-an-acl)); Tailscale refuses
to advertise a tag that is not owned. Then either advertise it while joining
(`sudo tailscale up --advertise-tags=tag:homelab-agent`) or, on a node that has
already joined, run `sudo tailscale set --advertise-tags=tag:homelab-agent`.

Key expiry: untagged nodes' keys expire after the tailnet's key-expiry period
(default 180 days) and the node then drops off the tailnet. Tagged nodes have key
expiry disabled by default. If you keep the node untagged, disable key expiry
for it in the admin console.

Then set the agent token and the bind address in a `.env` file next to
`docker-compose.agent.yml` (compose reads it automatically) and start the agent:

```bash
echo "AUTH_TOKEN=$(openssl rand -hex 32)" >> .env
echo "AGENT_BIND_IP=$(tailscale ip -4)" >> .env
chmod 600 .env
docker compose -f docker-compose.agent.yml up -d
```

Both lines append (`>>`) so an existing `.env` keeps its other keys; delete the
old `AUTH_TOKEN`/`AGENT_BIND_IP` entries first if you are rotating them. The
`chmod` keeps the token readable only by its owner.

`AGENT_BIND_IP` feeds the published port
(`${AGENT_BIND_IP:-0.0.0.0}:${AGENT_PORT:-8443}:8443`). Setting it to the
`100.x` address binds the agent to the tailnet interface only; the default
`0.0.0.0` publishes it on every interface, which is fine on a trusted LAN but
not on a public VPS. Confirm the port is not public:

```bash
ss -ltnp | grep "${AGENT_PORT:-8443}"
```

If you changed `AGENT_PORT`, grep that port instead. This should show the
`100.x.y.z` address and nothing like `0.0.0.0` or the VPS's public IP.

### If Docker starts before Tailscale

A host reboot can start Docker before `tailscaled` has an address. Docker does
**not** retry a container whose published port failed to bind: it exits with
"cannot assign requested address" and the restart policy does not help.
`AGENT_BIND_IP` set to a Tailscale IP therefore **requires** a systemd drop-in
that waits for the address before Docker starts:

```bash
sudo systemctl edit docker
```

`systemctl edit` creates the drop-in and reloads the unit itself, so no separate
`sudo systemctl daemon-reload` is needed (running it is harmless). Add:

```ini
[Unit]
After=tailscaled.service
Wants=tailscaled.service

[Service]
ExecStartPre=-/bin/sh -c 'for i in $(seq 1 60); do ip=$(tailscale ip -4 2>/dev/null) && [ -n "$ip" ] && ip -4 addr show | grep -Fq "inet $ip/" && exit 0; sleep 1; done; exit 0'
```

The wait is capped at about a minute so a logged-out or broken Tailscale can't
keep Docker (and every other container on the host) from starting. If it times
out, the agent fails to bind; fix Tailscale, then
`docker compose -f docker-compose.agent.yml up -d` to start it.

### On the home server

Install Tailscale on the host that runs the server (or on the machine that runs
`docker-compose.server.yml`) and log it in the same way:

```bash
curl -fsSL https://tailscale.com/install.sh | sh
sudo tailscale up
```

Nothing in the server compose file changes. The server container makes outbound
connections like any other client, so it reaches the agent over the tailnet.

In the server UI, add the VPS as a host:

- **URL**: `https://<vps-machine-name>.<your-tailnet>.ts.net:8443` (MagicDNS),
  or `https://100.x.y.z:8443` if the name does not resolve from the container.
- **API token**: the `AUTH_TOKEN` you set on the VPS.

The agent's certificate stays in `./certs` on the VPS, so the pinned
fingerprint survives container restarts.

If you also browse the UI over Tailscale — a node in the tailnet can open
`http://<server-node>.<your-tailnet>.ts.net:8080` — add that name to
`ALLOWED_HOSTS`, or the server answers HTTP 421 to the UI's requests. Set it in
the server's environment, for example:

```yaml
      - ALLOWED_HOSTS=mapper.lan,<server-node>.<your-tailnet>.ts.net
```

The server's `ports:` mapping is unchanged, so the UI is also reachable on the
host's other interfaces. If the server host has a public address and you want
the UI on the tailnet only, bind that mapping to the `100.x` address by hand:

```yaml
    ports:
      - "100.x.y.z:8080:8080"
```

### Restrict access with an ACL

Tailscale's default policy allows every device in your tailnet to reach every
port on every other device, which would let any of your devices talk to every
agent's 8443 (and the UI). Tighten it in the admin console under **Access
controls** (HuJSON). This lets a home server tagged `tag:homelab-server` reach
VPS nodes tagged `tag:homelab-agent` only on the agent's HTTPS port:

```jsonc
{
  "tagOwners": {
    "tag:homelab-agent": ["autogroup:admin"],
    "tag:homelab-server": ["autogroup:admin"]
  },
  "grants": [
    {
      "src": ["tag:homelab-server"],
      "dst": ["tag:homelab-agent"],
      "ip": ["tcp:8443"]
    },
    // Optional: your own devices may open the UI.
    {
      "src": ["autogroup:member"],
      "dst": ["tag:homelab-server"],
      "ip": ["tcp:8080"]
    }
  ]
}
```

Tags are applied when a node joins (`tailscale up --advertise-tags=...`, as
above) or from the machine's menu in the admin console. If you do not want to
tag the server, use its `100.x` address (or a `hosts` alias) in the grant's
`src` instead of `tag:homelab-server`. Anything not listed here is denied, so
keep your other rules in the same file if you already have a policy.

### Security notes for this setup

- **Keep the bearer token and certificate pinning.** Tailscale encrypts and
  authenticates the transport, but the agent still requires `AUTH_TOKEN`, and
  the server still pins the agent's certificate on first use. Both are
  independent of the network path, so a misconfigured tailnet does not hand out
  an unauthenticated agent.
- Certificate pinning ignores the certificate's hostname (the agent's
  self-signed certificate only covers its own hostname), so a MagicDNS name, a
  `100.x` address, or a LAN name are all fine as the host URL — the pinned
  fingerprint is what identifies the agent.
- **Never publish 8443 on a public interface.** Set `AGENT_BIND_IP` to the
  host's Tailscale IP on any host with a public address, and check with
  `ss -ltnp` after starting the agent. Tailscale access does not need a public
  port, so remove any `0.0.0.0:8443` mapping you had before.
- The agent's `AUTH_TOKEN` lives in `.env` on the VPS; keep that file out of
  git and readable only by its owner. Rotating it means removing and re-adding
  the host in the UI.

## Security notes

- **Authentication is off by default.** That is fine on a trusted LAN. If the UI
  is reachable from anywhere else, set `AUTH_ENABLED=true` with a strong
  `ADMIN_PASSWORD`, and put the UI behind a reverse proxy that terminates TLS
  (Caddy, nginx, Traefik, ...). The server itself speaks plain HTTP.
- Set `ALLOWED_HOSTS` to the hostnames you actually use for the UI. Requests
  with other `Host` headers are rejected, which blocks DNS-rebinding attacks.
- **The Docker socket is root-equivalent.** Even read-only access to
  `/var/run/docker.sock` lets the container inspect and interact with the Docker
  daemon, which is effectively root on that host. That is why the agent runs as
  root; only run it on hosts you trust, and mount nothing more than it needs.
- Agent traffic is HTTPS with a self-signed certificate pinned by the server.
  The token is still sent on every request, so do not expose agent port 8443 to
  the internet.
- **Agent tokens are stored in the server's SQLite database in plaintext.**
  The server needs them to call the agents, so there is no hashing. Protect the
  data volume (and its backups) accordingly.
- The UI is entirely local except for two cosmetic requests: the Inter and
  JetBrains Mono fonts are loaded from
  `fonts.googleapis.com`/`fonts.gstatic.com`, and app icons from
  `cdn.jsdelivr.net` (dashboard-icons), which reveals the image names (e.g.
  `postgres`) to that CDN. There are no other external requests.

See [SECURITY.md](./SECURITY.md) for how to report a vulnerability.

## Development

Each component is its own Go module and requires **Go 1.26+**:

```bash
cd agent
go test ./...
go vet ./...

cd ../server
go test ./...
go vet ./...
```

Run them locally:

```bash
(cd server && DB_PATH=./data.db go run .)
(cd agent && AUTH_TOKEN=$(openssl rand -hex 16) CERT_DIR=./certs go run .)
```

The agent needs access to the Docker socket to list containers; without it, it
serves system metrics only.

The compose files use published images, so `docker compose up --build` will not
build from source. To build images locally:

```bash
docker build -t homelab-mapper-server ./server
docker build -t homelab-mapper-agent ./agent
```

Then point the `image:` fields in the compose files at those tags.

### Demo data

`scripts/seed_test_data.py` fills an existing database with demo hosts and
containers. It **deletes all hosts and containers**, so it requires `--force`
and is meant for development only. Start the server once so it creates the
database and applies migrations, then:

```bash
python3 scripts/seed_test_data.py --force            # server/data.db
python3 scripts/seed_test_data.py --force ./data.db  # explicit path
```

The seeded hosts point at unreachable documentation IPs (`192.0.2.x`), so the
poller marks them offline within ~15–30 seconds. The script is for UI work only.

## CI and releases

GitHub Actions (`.github/workflows/ci.yml`) runs on every push to `main`, every
pull request to `main`, and tags matching `v*`:

- `gofmt`, `go vet`, `go test -race`, and `govulncheck` for both modules.
- Multi-arch (`linux/amd64`, `linux/arm64`) image builds with Buildx.

Images are published to the GitHub Container Registry:

- `ghcr.io/inanimran/homelab-mapper-server`
- `ghcr.io/inanimran/homelab-mapper-agent`

Tags:

- A stable git tag `vX.Y.Z` publishes `X.Y.Z`, `X.Y`, and `latest`. Prereleases
  (e.g. `v1.0.0-rc.1`) do not get `latest`.
- Every push to `main` publishes `edge`.
- Every build also gets a `sha-<commit>` tag.

Pull requests build images without pushing them.

## Upgrading from the old version

The agent and server contracts changed in a few backwards-incompatible ways:

- **Agent `AUTH_TOKEN` is required**, must be at least 16 printable ASCII
  characters with no spaces, and is checked against obvious placeholders. The
  old `AUTH_TOKEN=token` is rejected. Generate a new token per agent
  (`openssl rand -hex 32`) and enter the same token in the server UI.
- **Existing hosts must be re-added with their new token.** The UI has no edit
  function, so remove the host and add it again with the new token.
- **Authentication now defaults to off.** Previously setting `ADMIN_PASSWORD`
  enabled Basic auth. Now you must also set `AUTH_ENABLED=true`, and the server
  refuses to start if auth is enabled without a password.
- **`privileged: true` was removed** from the agent. Update your compose file to
  match; the agent only needs the Docker socket and read-only host mounts.
- **Both containers are now hardened** in the compose files: read-only root
  filesystems (only the data and `./certs` volumes are writable), all Linux
  capabilities dropped, and `no-new-privileges` set. Copy the updated compose
  files to pick this up.
- **New agent volumes:** `./certs` (persisted TLS certificate), the host
  `hostname` and `os-release` files under `/host/etc`, and the host root mounted
  read-only at `/hostfs` with `rslave` propagation. The `os-release` mount is
  what fills in the OS/distribution on the dashboard.
- **The server data directory is now a named volume** (`mapper_data`) instead of
  a bind mount. Named volumes get the image's uid 65532 ownership and avoid the
  permission crash loop on fresh installs. To keep your existing database, stop
  the old server first, then copy every `data.db*` file (including the `-wal` and
  `-shm` companions) into the new volume and give the whole directory to uid
  65532:

  ```bash
  docker compose down
  docker run --rm -v mapper_data:/data -v "$PWD/data:/old:ro" alpine \
    sh -c 'cp /old/data.db* /data/ && chown -R 65532:65532 /data'
  ```

  If you keep a bind mount instead, `chown -R 65532:65532 ./data`.
- **Images moved from Docker Hub to GHCR.** Replace the old Docker Hub image
  names with `ghcr.io/inanimran/homelab-mapper-server` and
  `ghcr.io/inanimran/homelab-mapper-agent` in your compose files.
- **Version numbers now come from git tags**, so the `VERSION` files are gone.

License: TBD
