# Homelab Mapper

A lightweight, secure, and modern tool to automatically map and monitor the
hosts and deployed Docker apps in your homelab. A small agent on each host
reports system metrics and running containers over HTTPS; a central server polls
the agents, stores the results in SQLite, and shows them as a dashboard and a
topology diagram.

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

- Dashboard of all hosts with CPU, memory, disk, uptime, hostname, and OS.
- Grid and diagram views of the Docker containers on each host, with a
  container inspector for image, state, ports, and resource usage.
- Pull-based: agents listen over HTTPS and the server polls them, so agents
  need no outbound access.
- Certificate pinning (trust on first use) plus token authentication between
  server and agents.
- Optional HTTP Basic auth for the UI, host-header validation, login throttling,
  and security headers.
- Single Go binary per component, SQLite storage, no external dependencies.
- Multi-arch images for `linux/amd64` and `linux/arm64`.

## Quick start

**1. Server.** On your management node, download `docker-compose.server.yml` and
start it. The dashboard is served at `http://<server-ip>:8080`.

```bash
curl -fsSLO https://raw.githubusercontent.com/inanimran/homelab-mapper/main/docker-compose.server.yml
docker compose -f docker-compose.server.yml up -d
```

**2. Agent.** On every host you want to monitor, download
`docker-compose.agent.yml`, generate a token, and start it. The compose file
refuses to start without `AUTH_TOKEN`.

```bash
curl -fsSLO https://raw.githubusercontent.com/inanimran/homelab-mapper/main/docker-compose.agent.yml
echo "AUTH_TOKEN=$(openssl rand -hex 32)" > .env
docker compose -f docker-compose.agent.yml up -d
```

**3. Add the host.** In the server UI, click **+ Add Host** and enter:

- **Name**: a label for the host
- **URL**: `https://<agent-ip>:8443`
- **API token**: the `AUTH_TOKEN` you set on that agent

To try everything on one machine, download the combined `docker-compose.yml`,
which runs the server and an agent together (add the agent with the URL
`https://agent:8443`):

```bash
curl -fsSLO https://raw.githubusercontent.com/inanimran/homelab-mapper/main/docker-compose.yml
echo "AUTH_TOKEN=$(openssl rand -hex 32)" > .env
docker compose up -d
```

Images are published as `:edge` from every push to `main` and as `:latest` from
the first `v*` release. The compose files use `:latest`. Until the first release
is tagged, switch them to `:edge`:

```bash
sed -i 's/:latest/:edge/g' docker-compose*.yml
```

## How TLS pinning works

The agent generates a **self-signed certificate** on first startup and keeps it
in `./certs`, so it survives restarts. The server does not use the system CA
store for agents; on the first successful poll it pins the SHA-256 fingerprint
of the certificate the agent presented.

- Each host card shows a **Verified** badge while the agent presents the pinned
  certificate, and **Unverified** before the first successful poll or after the
  certificate changed.
- To see the full fingerprint, click the badge or choose **Show fingerprint**
  in the card's `⋯` menu, and compare it with the one the agent logs on startup
  (`docker logs <agent>`).
- If a later poll presents a different certificate, the host shows
  **Cert changed** with both fingerprints, and its data stops updating. Compare
  the new fingerprint with the agent's startup log, then click **Trust cert**
  to pin it and resume collection.

## Documentation

- [Deployment](./docs/deployment.md): production setup, configuration
  reference, and [running on a NAS](./docs/deployment.md#running-on-a-nas).
- [Tailscale](./docs/tailscale.md): agents on a VPS or behind NAT, reached over
  a tailnet.
- [Security notes](./docs/security.md): what to protect and why.
- [Development](./docs/development.md): building, testing, demo data, CI and
  releases.

See [SECURITY.md](./SECURITY.md) for how to report a vulnerability.

License: TBD
