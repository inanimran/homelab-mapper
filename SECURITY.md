# Security Policy

## Supported versions

Only the latest release of Homelab Mapper receives security fixes. Please
upgrade to the newest release before reporting an issue.

## Reporting a vulnerability

Please report vulnerabilities **privately**: use the **Report a vulnerability**
button on this repository's Security tab ([direct link](../../security/advisories/new)).
It opens a private security advisory on this repository. Do not open a public
issue, pull request, or discussion for a suspected vulnerability.

Include as much as you can:

- the affected component and version (or commit),
- steps to reproduce, and
- the impact you expect.

## Scope notes

A few design decisions are intentional and worth knowing before reporting:

- **The agent runs as root and has access to the Docker socket**, because it
  needs to inspect containers. Docker socket access is root-equivalent on that
  host. Only run the agent on hosts you trust.
- **The server stores agent tokens in its SQLite database in plaintext.** It
  needs the tokens to poll the agents, so they cannot be hashed. The data volume
  and its backups must be protected accordingly.
- **UI authentication is off by default.** That is intended for trusted LANs.
  If the UI is exposed beyond your LAN, enable `AUTH_ENABLED` and put the UI
  behind a TLS-terminating reverse proxy.

See [docs/security.md](./docs/security.md) for security notes on deploying Homelab Mapper.
