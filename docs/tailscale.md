# Agents on a VPS / server behind NAT (Tailscale)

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

## On the VPS (agent host)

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

## If Docker starts before Tailscale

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

## On the home server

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

## Restrict access with an ACL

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

## Security notes for this setup

See [Tailscale setups](./security.md#tailscale-setups) in the security notes.
