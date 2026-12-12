# Security notes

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
  `cdn.jsdelivr.net` (dashboard-icons). To find an icon, the browser asks that
  CDN for slugs built from each container's image name, image namespace and
  the words in its container name (e.g. `postgres`, `immich-server`), so those
  names are visible to jsdelivr. There are no other external requests.

## Tailscale setups

These apply when agents are reached over Tailscale, as described in
[Agents on a VPS / server behind NAT (Tailscale)](./tailscale.md).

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

See [SECURITY.md](../SECURITY.md) for how to report a vulnerability.
