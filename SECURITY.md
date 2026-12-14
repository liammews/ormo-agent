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
  The only thing it reads from a reply is which kinds of data to collect.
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
