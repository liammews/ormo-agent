# ormo-agent

The open-source agent behind [Ormo](https://ormo.dev). It's a small Go binary that reads
your machine's health and sends it to Ormo every few seconds.

It runs on **Linux**, **macOS** and **Windows** (amd64 and arm64).

## How it works

- **It only sends data out.** Every few seconds the agent POSTs one JSON heartbeat to your
  ingest endpoint, using your machine's token. It opens no ports and listens for nothing.
- **It can't be controlled remotely.** It reads two things from the server's reply: which
  kinds of data your workspace wants collected (Settings → Data collection), and which
  [uptime checks](#uptime-checks) to run. Nothing in a reply can make it run a command.
- **It's easy to audit.** About 2,500 lines of Go with two dependencies:
  [gopsutil](https://github.com/shirou/gopsutil) and
  [kardianos/service](https://github.com/kardianos/service). The full payload is defined in
  [`types.go`](types.go).

## What it collects

| Data | Details |
| --- | --- |
| System | Hostname, OS and version, architecture, uptime, agent version |
| CPU | Model, cores, usage overall and per core, load averages, temperature |
| Memory | Used, available, cache, swap |
| Disks | Each mount's size, usage and read / write rate |
| Network | Receive and send rates and totals |
| GPU | Name, utilisation, temperature, power and memory, where the GPU reports them. NVIDIA via `nvidia-smi` (Linux and Windows); AMD (`amdgpu`) and Intel (`i915`, `xe`) on Linux from `/sys/class/drm`; Apple Silicon via `ioreg`. Intel utilisation is how much of the time the GPU was awake; Intel power isn't read, and Intel memory and temperature only on Arc cards using `xe`. Apple's memory is what the GPU has in use out of system RAM |
| Processes | The busiest processes: name, PID, CPU and memory. **Never their command lines.** |
| Services | Recognised AI and infrastructure processes (Ollama, LM Studio, coding agents, n8n…) grouped by name, with their resource use |
| Containers | Docker containers: name, image, state, health, CPU, memory, network, ports |
| Package updates | How many updates are pending, checked every 3 hours with `apt`, `dnf`, `pacman` (`checkupdates`), `apk` or `brew` |
| Events | Reboots, and whether the machine shut down cleanly first or crashed. On Linux: processes the kernel killed for running out of memory (name and PID, read from the kernel log, or just a count where the agent can't read it) and the names of failed systemd units. Containers that crashed or ran out of memory: name, image and exit code. **Never log lines.** |

Processes, services, containers, package updates and events can each be turned off for
your workspace in **Settings → Data collection**.

On Windows there's no CPU temperature or package update count yet, and GPUs are NVIDIA
only. Disks are drive letters, with the system drive (usually `C:`) first.

## Uptime checks

From 0.10.0, Ormo can ask a machine's agent to check targets the machine can reach, such
as a web app on the LAN, a database port or a NAS behind Tailscale. Those checks are
HTTP(S) requests, TCP connects or pings, nothing else.

- **Who decides.** Only a workspace's owners and admins can give a machine checks. They
  can point them at anything the machine can reach, **including private addresses on
  its network**, which is what the checks are for.
- **What's always refused.** Cloud metadata endpoints (`169.254.169.254`,
  `fd00:ec2::254`, `100.100.100.200`, and the same addresses in IPv4-mapped, NAT64 and
  6to4 form). The address is checked when each connection opens, redirects included, so a
  DNS name or a redirect can't get round it.
- **What's never sent.** Requests carry no credentials and no cookies. They ignore proxy
  settings and don't pass a Referer on redirects. Response bodies are read only to look
  for a keyword, and never leave the machine. Errors are reported without the URL's path
  or query.
- **Leases.** Each assignment expires a few heartbeats after Ormo last renewed it. A
  machine that's deleted, revoked or cut off from Ormo stops checking on its own.
- **Turn them off** with `--no-checks` (or `ORMO_NO_CHECKS=1`). The agent tells Ormo
  that checks are off, and Ormo then shows its checks as turned off on this machine.
  With the installer: `… | sh -s -- … --no-checks`.

Ping checks use the system `ping`, and the Docker image includes it. Where ping can't
run (not installed, or not permitted), the check reports that rather than a host being
down.

## Install

The easiest way is the one-line command from your Ormo dashboard (**Add machine**). It
downloads the right binary from this repo's Releases, checks its SHA-256, and registers a
background service (systemd on Linux, launchd on macOS, a Windows service on Windows,
installed in `C:\Program Files\Ormo` from an Administrator PowerShell).

The Windows binaries aren't code-signed yet, so Microsoft Defender SmartScreen may warn
about them if you download one in a browser. The install command downloads it with
PowerShell and checks its SHA-256, like the Linux and macOS ones.

The install command fetches its installer from your Ormo server (`/install.sh` on Linux
and macOS, `/install.ps1` on Windows), not from this repo. Ormo writes it for the agent
release it hands out, with each binary's SHA-256 pinned inside, so it always matches the
version your server expects. To read it before you run it, open that address in a
browser, or save it first:

```sh
curl -fsSL https://<your Ormo address>/install.sh -o install.sh
less install.sh
sh install.sh --code <install code>
```

### Where the token is kept

The agent swaps the one-time install code for this machine's token and saves it in a file
only the agent's user can read. The token never goes into the service definition or onto
a command line, where every user on the machine could see it.

| | Token file |
| --- | --- |
| Linux (root) | `/var/lib/ormo-agent/token` |
| Linux (user) | `~/.config/ormo-agent/token` |
| macOS (root) | `/Library/Application Support/ormo-agent/token` |
| macOS (user) | `~/Library/Application Support/ormo-agent/token` |
| Windows | `C:\ProgramData\ormo-agent\token` (SYSTEM and Administrators only) |

Each token belongs to one machine and can only send that machine's metrics. Reconnecting
the machine in Ormo revokes the old token straight away.

### Updating

Ormo shows **Update available** in the machine's settings when your server offers a newer
agent. On the machine, as the user that installed it (with `sudo` if you used `sudo`; on
Windows, in PowerShell opened as Administrator):

```sh
ormo-agent update
```

It asks your Ormo server which release it offers and stops there if you already have it.
Otherwise it downloads that build, checks its SHA-256 against the one the server pins (the
same check as the install command), and runs it once to make sure it works here. Then it
swaps it in, keeping the old one as `ormo-agent.previous`, and restarts the service. If the
new version doesn't start within 20 seconds, the old one goes back.

On Linux, an install just for your user made by an earlier agent has a systemd unit that
doesn't start at login or boot (it's wanted by `multi-user.target`, which a user's services
never reach). `ormo-agent update` fixes it first, even when there's nothing to update,
without restarting the agent.

You run it; the agent never updates itself because a server told it to. It finds your
server from the `endpoint` file the running agent keeps next to its token, or from
`--endpoint`. Agents older than 0.7.0 don't have the command: use the update command Ormo
shows instead, which keeps the machine's token too.

In Docker, update the container's image instead, as Ormo's **Update** button explains.

### Verify a release yourself

Every release binary is built by GitHub Actions from a tagged commit, with a checksum and
a signed provenance attestation:

```sh
sha256sum -c checksums.txt --ignore-missing
gh attestation verify ormo-agent-linux-amd64 --repo liammews/ormo-agent
```

## Ormo CLI

Run the companion CLI from a terminal. From this checkout:

```sh
make build
./bin/ormo login
```

Enter the terminal code in the browser, then check the device and workspace before approving.
For SSH, use `ormo login --no-browser` and open the printed URL on another device.
Owners and admins can approve a login. Each approval creates a read-only key named
**CLI on <hostname>** in **Settings → API keys**, where you can revoke it.

Run `ormo status` for a fleet table with connection state, uptime, CPU, RAM and last check-in.
Offline machines show their last check-in, and machines awaiting their first heartbeat show as pending.
For one machine, run `ormo status mac-mini` to see its last heartbeat, CPU, memory, disks,
network rates and top processes when available. Use a display name, hostname or exact device ID.
Names are case-insensitive and spaces can be written as hyphens, so `mac-mini` matches
`Mac Mini`. Both views use the API URL and key from your saved login.

Use `ormo status --watch` for the fleet or `ormo status mac-mini --watch` for one machine.
The terminal refreshes every five seconds. If the API is temporarily unavailable, the last
snapshot stays on screen with a stale indicator and its last successful refresh time.
Press Ctrl+C to exit. When piped, watch prints successive plain-text snapshots.

Add `--json` to either view for machine-readable output (`ormo status --json` or
`ormo status mac-mini --json`). Combining `--watch --json` streams one compact JSON object
per line (NDJSON) on stdout and writes any transient refresh warnings to stderr.

Other CLI commands:
- `ormo alerts [machine] [--limit N] [--json]` — recent alerts across the workspace or for one machine
- `ormo containers [machine] [--json]` — running Docker containers across your hosts or for one machine
- `ormo open [machine] [--print]` — open the dashboard or a machine page in your browser (`ORMO_WEB_URL` overrides the web URL)
- `ormo whoami [--json]` — show the signed-in workspace, API server, and fleet counts
- `ormo logout` — remove saved credentials from this machine

For an existing key, use `ormo login --key -` to read it from stdin. Browser and explicit
key logins save credentials in an owner-only file under the OS user config directory
(`ormo/credentials.json`). To verify a key in CI without saving it, set `ORMO_API_KEY`
and run `ormo login`. Set `ORMO_API_URL` to point the CLI at a staging or local ingest
server. Browser approval needs Postgres and Supabase Auth.

## Docker

For NAS boxes (Unraid, Synology, TrueNAS) and anything else that runs containers.
Ormo → Add machine → **Docker** gives you a `compose.yaml` with a one-time install code
filled in. Save it in its own folder, then run:

```sh
echo "DOCKER_GID=$(stat -c %g /var/run/docker.sock)" > .env && docker compose up -d
```

The agent gets no view of your files:

- **No host `/proc`, `/sys` or `/etc`.** CPU, memory, load, uptime and disk I/O come from
  the kernel's host-wide counters, which the container's own `/proc` already shows. The
  only host file it sees is `/etc/os-release` (and `/etc/unraid-version` on Unraid).
- **Network counters** come from `ormo-netdev`, a sidecar on the host network that copies
  `/proc/net/dev` into a 64 KB tmpfs volume every 2 seconds. It runs `cat`, `mv` and
  `sleep`, nothing else.
- **Disk sizes** come from an empty folder on the host disk, since `statfs` on any folder
  reports its whole filesystem (`ORMO_DISKS=/host/disk=/`). On Unraid, folders inside
  `/mnt/user` report per-share sizes, so `ormo-disks`, a sidecar with **no network**,
  writes `stat -f` numbers for the array and any pools to a tmpfs file
  (`ORMO_DISK_STATS_PATH`).
- **Docker stats** go through [socket-proxy](https://github.com/wollomatic/socket-proxy),
  which allows only `GET /containers/json`, `GET /containers/<id>/stats` and `GET /events`
  (to see containers crash), only from the agent, on an internal network with no internet
  access. Inspect (which shows every
  container's environment variables), logs, exec and all writes are refused.
- **Every container** runs as a non-root user with a read-only filesystem, no
  capabilities, `no-new-privileges` and a memory limit, and every image is pinned by
  digest.
- **The token** lives in the `ormo-agent` volume, swapped for the install code on first
  start.

The container doesn't report processes, services or package updates: it can only see
its own.

### Unraid: one container from the Apps tab

[`templates/ormo-agent.xml`](templates/ormo-agent.xml) is an Unraid template: the
agent alone, with no sidecars and no `.env`, filled in from Unraid's own form. Paste the
install code and your Ormo server's address, then Apply.

It trades some of the isolation above for that:

- **Host network**, so the container's own network counters are the server's.
- **`/mnt` read-only at `/disks/mnt`.** The agent reports every disk below
  `ORMO_DISKS_DIR` (`/disks` in the image) by its host path: the array (`/mnt/user`),
  each pool and any unassigned disks, without the array's per-disk mounts, network
  shares, folders in RAM (a pool that didn't mount) or the ZFS datasets inside a pool.
  It only calls `statfs`, but unlike the sidecar it could read those files.
- **The Docker socket, read-only**, joined with `--group-add=281` (Unraid's docker
  group). The agent refuses any Docker call but `GET /containers/json` and
  `GET /containers/<id>/stats` itself; that keeps a bug from ever calling anything else,
  but unlike the proxy it can't stop code running inside the agent.
- **Unraid's container user, `nobody:users` (99:100)**, so it owns the appdata folder
  Unraid creates for its token. Still not root, with a read-only filesystem, no
  capabilities, `no-new-privileges` and a memory limit.

To try it before it's in Community Apps, from a terminal on the server:

```sh
wget -O /boot/config/plugins/dockerMan/templates-user/my-ormo-agent.xml \
  https://raw.githubusercontent.com/liammews/ormo-agent/main/templates/ormo-agent.xml
```

then Docker → Add Container → Template: ormo-agent.

## Run it by hand

```sh
# Once: swap an install code for a token, saved in the state dir
ORMO_INSTALL_CODE=oic_... ormo-agent --endpoint https://ingest.ormo.dev/v1/ingest --enrol
# Then
ormo-agent --endpoint https://ingest.ormo.dev/v1/ingest
```

Typed on its own in a terminal where the agent is already installed as a service,
`ormo-agent` doesn't start a second copy: it says the service is there, whether it's
running, and how to update it. Give it any flag to run a copy anyway.

| Flag | Env var | Default | |
| --- | --- | --- | --- |
| `--endpoint` | `ORMO_ENDPOINT` | the installed agent's server, else `http://localhost:4000/v1/ingest` | Ingest URL, or just the server's address (`https://ormo.example` means `https://ormo.example/v1/ingest`) |
| | `ORMO_TOKEN` | | This machine's token, if you're not using an install code. (`--token` still works but shows the token in `ps`.) |
| `--interval` | `ORMO_INTERVAL` | `5s` | How often to send a heartbeat (minimum 5s) |
| `--top-procs` | `ORMO_TOP_PROCS` | `8` | How many top processes to report (0–25) |
| `--device-id` | `ORMO_DEVICE_ID` | derived from the host ID | Override the machine's ID |
| | `ORMO_INSTALL_CODE` | | One-time code to enrol with; the token it's swapped for is saved in the state dir |
| `--enrol` | | | Enrol with the install code, save the token, and exit |
| | `ORMO_DISKS` | discovered | Disks to report, as `path=name,…`: an empty folder per disk (the image uses this) |
| | `ORMO_DISK_STATS_PATH` | | A file of `stat -f -c '%n %S %b %f %a'` lines to report disks from |
| | `ORMO_DISKS_DIR` | `/disks` in the image | Report the disks mounted below this folder by their host path (`/disks/mnt/tank` is `/mnt/tank`) |
| | `ORMO_NET_DEV_PATH` | | A copy of the host's `/proc/net/dev` to read network counters from (the compose file's sidecar) |
| `--state-dir` | `ORMO_STATE_DIR` | see [above](#where-the-token-is-kept) | Where the token and device ID are kept (`/data` in the image) |
| `--name` | `ORMO_NAME` | the hostname | Machine name to enrol with |
| | `ORMO_HOSTNAME` | the kernel's | Hostname to report |
| `--no-checks` | `ORMO_NO_CHECKS` | off | Don't run [uptime checks](#uptime-checks) for the workspace |
| `--once` | | | Send one heartbeat and exit |
| `--service` | | | `install`, `uninstall`, `start`, `stop` or `restart` the background service |

## Build from source

Requires the Go version in [`go.mod`](go.mod).

```sh
make build     # bin/ormo-agent, bin/ormo and bin/ormo-probe for this machine
make release   # every platform, into dist/, with checksums.txt
make vet       # go vet + gofmt
```

`cmd/ormo-probe` is the probe Ormo runs on its own servers for external uptime checks
(Linux amd64 and arm64 only). It shares the check code in `internal/checks` with the
agent, but its policy is stricter: public addresses only. The wire formats for both
are in [docs/checks-protocol.md](docs/checks-protocol.md).

## Security

Found a vulnerability? Please report it privately; see [SECURITY.md](SECURITY.md).

## Contributing

This repo is public first so you can see exactly what runs on your machines, but
contributions are welcome, especially from people who know their way around system
metrics, Go or a particular platform.

- **Bugs and questions:** open an issue.
- **Pull requests:** for anything bigger than a small fix, open an issue first so we can
  agree on the approach before you put time in.
- **Keep the promises above:** the agent stays outbound-only, never accepts commands, and
  never sends command lines. PRs that change that won't be merged.
- **Security issues** go through [SECURITY.md](SECURITY.md), not public issues.

## License

[MIT](LICENSE). Third-party notices are in
[THIRD_PARTY_LICENSES.txt](THIRD_PARTY_LICENSES.txt).
