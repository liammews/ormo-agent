# Security policy

The agent runs on your machines, so we take its security seriously.

## Reporting a vulnerability

Please **don't open a public issue**. Report it privately through GitHub:
**Security → Report a vulnerability** on this repository.

We'll acknowledge your report within 3 working days and keep you updated until it's fixed.
Once a fix is released we're happy to credit you, if you'd like.

## Supported versions

Security fixes go into the latest release.

## Design

- **Outbound only.** The agent sends metrics to your ingest endpoint over HTTPS. It opens
  no ports and accepts no commands.
- **No remote execution.** Nothing the server sends back can make the agent run code.
  A reply sets which kinds of data to collect and which uptime checks to run.
- **Uptime checks reach your network.** A workspace's owners and admins can have a machine
  check HTTP(S), TCP and ping targets it can reach, including private (LAN, Tailscale)
  addresses. Cloud metadata endpoints are always refused, checked on every connection
  including redirects. Checks use no proxy and send no credentials, cookies or Referer.
  Bodies are only searched for a keyword and never sent, and errors leave out URL paths
  and queries. An assignment lapses unless Ormo renews it, and stops when the machine's
  token is rejected. Run the agent with `--no-checks` (or `ORMO_NO_CHECKS=1`) to turn
  checks off on a machine.
- **The token stays private.** It's kept in a file only the agent's user can read, never
  in the service definition or on a command line. Each token is tied to one machine, can
  only send that machine's metrics, and is revoked when the machine is reconnected.
- **No command lines.** Processes are reported by name and resource use only. Full command
  lines, which can contain passwords, are never sent.
- **Verifiable builds.** Every release binary has a SHA-256 checksum and a signed build
  provenance attestation:

  ```sh
  gh attestation verify ormo-agent-linux-amd64 --repo liammews/ormo-agent
  ```
