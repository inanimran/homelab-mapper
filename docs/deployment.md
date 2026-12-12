# Deployment

Run the server on one machine and an agent on every host you want to monitor.
For a single-machine trial, see [Quick start](../README.md#quick-start).


## 1. Server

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

## 2. Agents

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

## 3. Link them up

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

## Configuration

### Server

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8080` | HTTP port for the web UI and API. |
| `DB_PATH` | `data.db` | Path to the SQLite database. In the compose files: `/data/data.db`. |
| `AUTH_ENABLED` | `false` | Set to `true` to require HTTP Basic auth. When enabled, `ADMIN_PASSWORD` must be set or the server refuses to start. |
| `ADMIN_USER` | `admin` | Basic auth username for the UI. |
| `ADMIN_PASSWORD` | *(empty)* | Basic auth password. Required when `AUTH_ENABLED=true`. |
| `ALLOWED_HOSTS` | *(empty)* | Comma-separated hostnames the UI is reached at, e.g. `mapper.lan,192.0.2.10`. Entries are normalised (a port, square brackets and a trailing dot are ignored), so `mapper.lan`, `mapper.lan:8080`, `192.0.2.10`, `::1`, and `[::1]:8080` all match. Requests with any other `Host` header get HTTP 421, which protects against DNS rebinding. Recommended especially with auth off. Empty allows any host. |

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

### Agent

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `8443` | HTTPS port the agent serves on. |
| `AUTH_TOKEN` | *(none)* | **Required.** Bearer token the server must present. At least 16 printable ASCII characters with no spaces; placeholders like `change-me` are rejected. Generate with `openssl rand -hex 32`. |
| `CERT_DIR` | `/certs` | Directory where the self-signed certificate and key are stored and persisted. |
| `HOST_ETC` | *(empty)* | Directory containing the host's `hostname` and `os-release` files, used for the hostname and OS/distribution shown in the UI. When unset, the agent reports the hostname and OS visible inside its own container; the scratch image has neither `/etc/hostname` nor `/etc/os-release` of its own, so those fields would be blank. The compose files mount `/etc/hostname` and `/etc/os-release` from the host at `/host/etc/hostname` and `/host/etc/os-release` and set `HOST_ETC=/host/etc`, which is what makes the dashboard show the real host name and distro. |
| `DISK_PATH` | `/` | Filesystem path whose disk usage is reported. Use `/hostfs` when the host root is mounted there. |
| `AGENT_BIND_IP` | `0.0.0.0` | *Compose-level variable, not passed to the container.* Host address the agent's port is published on. On a VPS with Tailscale, set it to the host's Tailscale IP (`tailscale ip -4`) so the agent is reachable only over the tailnet; the default publishes on every interface, which is fine on a trusted LAN. |
| `AGENT_PORT` | `8443` | *Compose-level variable, not passed to the container.* Port the agent is published on, on the host. The container itself always listens on `8443`, so change this only if that host port is already taken. |

## Running on a NAS

The agent runs on most NAS systems that ship Docker, with a few adjustments.

- The agent needs **Docker 19.03 or newer** (Engine API 1.40+; the client
  negotiates the version). Synology Container Manager, Unraid, TrueNAS SCALE
  24.10+ and QNAP Container Station qualify; the old Docker package on DSM 6
  may be too old.
- Images are built for `linux/amd64` and `linux/arm64` only, so 32-bit ARM NAS
  models won't work.
- **Disk usage:** the compose file mounts `/` at `/hostfs` and sets
  `DISK_PATH=/hostfs`. On a NAS, `/` is the small system partition, so mount the
  data volume there instead, for example:

  ```yaml
      - /volume1:/hostfs:ro        # Synology
      # - /mnt/user:/hostfs:ro     # Unraid
      # - /mnt/<pool>:/hostfs:ro   # TrueNAS SCALE: the pool's mount point
  ```

  This replaces the `- /:/hostfs:ro,rslave` line; `DISK_PATH` stays `/hostfs`.

- If the NAS has no `/etc/os-release`, drop the
  `/etc/os-release:/host/etc/os-release:ro` line. Otherwise Docker creates an
  empty directory at that path on the host, and the card just won't show a
  distribution.
- The Synology Container Manager **Project** feature and the Unraid compose
  plugins accept `docker-compose.agent.yml` as is. Keep `.env` and `./certs`
  next to it.
