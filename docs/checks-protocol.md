# Uptime check wire formats

How Ormo talks to the agent (internal checks) and to `ormo-probe` (external checks).
Both share `internal/checks`, which runs one attempt of a check under an address policy.

## Shared

**Spec.** `kind` is `http`, `tcp` or `ping`. `target` is a URL (http/https, no
credentials, max 2048), `host:port`, or a host. `timeoutMs` is 1000-30000 (anything else
means 10000). `expectedStatuses` is `int[] | null`, where null or empty means any 2xx.
`keyword` is `string | null` (max 200). `keywordMode` is `"present" | "absent" | null`,
where null means present. `followRedirects` follows up to 5 hops.

**Behaviour.**
- HTTP sends a GET. Without a keyword, the body is never read. With one, at most 64 KiB is
  read.
- Every dial resolves the name itself. If **any** answer is blocked, the target is
  refused. The dialer's Control hook re-checks the address actually connected to. This
  covers TCP, TLS and every redirect hop.
- No environment proxy. Redirects drop userinfo, `Referer`, `Authorization` and
  `Cookie`.
- Ping resolves and checks first, then runs the system `ping` against the numeric
  address. On Windows that's `-n 1 -w <ms>`. If ping is missing or not permitted, the
  result is `unavailable`.
- SSL details come from the first verified TLS handshake on the first connection, which
  is always to the target's own origin (keep-alives are off), and never from a redirect's.
- A body cut short by the timeout or an error fails the check, even when the keyword
  was already seen.

**Error codes.** `timeout`, `refused`, `dns`, `tls`, `status`, `keyword`, `blocked`,
`unreachable`, `unavailable`, `other`. `error` is a fixed, short message (max 160). It
never includes a URL, path, query, keyword, body or raw Go error.

**Policies.**
- Agent: refuses cloud metadata only: 169.254.169.254, 100.100.100.200 and fd00:ec2::254,
  including IPv4-mapped, translated, compatible, NAT64 (64:ff9b::/96 and every RFC 6052
  layout of 64:ff9b:1::/48), 6to4 and Teredo forms.
- External (probe): refuses the same ranges as Ormo's `safe-request.ts`, plus all of
  64:ff9b::/96 and 64:ff9b:1::/48. It also refuses any 6to4 or Teredo address that embeds
  a blocked IPv4, any zone id, and the probe's own interface addresses.
- Test vectors shared with Ormo's TypeScript validator are in
  `internal/checks/testdata/address-vectors.json`.

## Agent (heartbeat, `POST /v1/ingest`)

Request, from 0.10.0 on, on every heartbeat:

```json
{
  "checks": { "protocol": 2, "enabled": true },
  "checkResults": [{
    "id": "chk_…", "generation": 3, "bootNonce": "9f2c…(16 hex)", "runSeq": 41,
    "checkedAt": "2026-12-16T09:00:00.000Z", "ok": false, "retried": true,
    "responseMs": 812, "statusCode": 503, "errorCode": "status", "error": "HTTP 503 (expected 2xx)",
    "dropped": 0, "sslNotAfter": "2027-02-01T12:00:00Z", "sslIssuer": "R11", "sslFingerprint": "…(64 hex)"
  }]
}
```

- `enabled` is false under `--no-checks`. In that case the agent sends no results and
  ignores assignments.
- `bootNonce` is random per agent process. `runSeq` counts up within it, once per run.
- A run is one attempt or, after a failure other than `blocked`/`unavailable`, a
  re-check 2 s later. That re-check is reported in place of the first attempt, with
  `retried: true`.
- `checkedAt` is when the reported attempt started, by the agent's clock.
- Results go out oldest first, at most 50 per heartbeat. Each check queues at most 20.
  `dropped` on a check's next result counts the ones lost in between.
- Results are kept for later on network errors, 429 and 5xx. They're held back for
  5 s × 2^(n-1), up to 5 min, or for as long as `Retry-After` asks (seconds or an HTTP
  date), up to 1 h. They're dropped on 400/413. The backoff ends only when a heartbeat
  carrying results goes through.
- On 401/403 every check stops and queued results are dropped.

Reply:

```json
{
  "checksV2": {
    "leaseUntil": "2026-12-16T09:01:00Z",
    "checks": [{ "id": "chk_…", "generation": 3, "kind": "http", "target": "https://nas.lan/",
                 "intervalSec": 60, "timeoutMs": 10000, "expectedStatuses": null,
                 "keyword": null, "keywordMode": null, "followRedirects": true }]
  }
}
```

- The lease is measured from the reply's `Date` header, so a skewed agent clock doesn't
  stretch it. Without the header the agent uses its own clock. The lease is capped at
  1 h. A missing or past `leaseUntil` stops everything.
- The lease is enforced by a timer and by the wall clock before every attempt, every
  connection (redirects included) and every enqueued result. A machine
  that slept past its lease stops on waking, rather than running out the rest of the
  timer.
- A reply without `checksV2` doesn't renew the lease. `checks: []` means run nothing.
- A check keeps running while its generation and spec are unchanged, and restarts when
  either changes. New checks first run at a random point in min(interval, 60 s).
  Intervals are floored at 30 s.
- The old `checks` field is ignored.
- A reply over 256 KiB, or one that isn't JSON, counts as delivered but isn't applied.

## Probe (`ormo-probe`)

Environment: `ORMO_URL` (https, or http for localhost), `PROBE_ID`, `PROBE_TOKEN`
(`prb_…`) and `PROBE_CONCURRENCY` (default 32). Every request carries
`Authorization: Bearer <token>`.

`POST /v1/probe/poll` is a long poll. Ormo holds it for up to 20 s, and the client times
out at 35 s.

```json
{ "probeId": "lon-1", "version": "0.10.0", "sentAt": "…", "lastRttMs": 42, "clockSynced": true,
  "running": 3, "capacity": 32,
  "canaries": [{ "name": "tcp-1.1.1.1", "ok": true, "responseMs": 6, "checkedAt": "…" }] }
```
→
```json
{ "jobs": [{ "jobId": "…", "roundId": "…", "checkId": "chk_…", "generation": 3, "attempt": "primary",
             "spec": { "kind": "http", "target": "…", "expectedStatuses": null, "keyword": null,
                       "keywordMode": null, "followRedirects": true },
             "timeoutMs": 10000, "deadlineInMs": 13000 }],
  "heldMs": 18000, "retryInMs": 0 }
```

- `lastRttMs` is the previous exchange's round trip, minus `heldMs` for a poll.
  `clockSynced` comes from adjtimex and is absent when unknown.
- Canaries run every 60 s, in quarantine too: TCP 443 to 1.1.1.1 and 8.8.8.8, and HTTPS
  to `<ORMO_URL>/healthz`. The Ormo canary uses the agent policy, because its URL comes
  from the operator and may be loopback in local dev. The poll carries the latest result
  of each.
- `running` counts jobs received and not yet handed to the sender, including jobs
  waiting for a slot. A slot is held until its result is handed off.
- The probe takes no jobs until it has listed its own addresses. A later failed listing
  keeps the last good list.
- A job not started before `deadlineInMs` (measured from receipt) gets an `unavailable`
  result. A running job is cut off at its deadline.
- Errors back off from 1 s to 30 s, with jitter. 401/403 waits about a minute.

`POST /v1/probe/results` is sent as soon as results are ready, at most 50 per post:

```json
{ "probeId": "lon-1", "results": [{ "jobId": "…", "roundId": "…", "checkId": "chk_…", "generation": 3,
  "attempt": "primary", "ok": true, "responseMs": 120, "statusCode": 200, "queuedMs": 2, "durationMs": 121,
  "sslNotAfter": "…", "sslIssuer": "…", "sslFingerprint": "…" }] }
```
→ `{ "acked": ["<jobId>", …] }`

- Up to 4 posts run at once, each with a 10 s limit. First sends go before retries,
  and retries never hold the last slot, so a fresh confirm always has one. Each unacknowledged result is retried on its own backoff (1 s, doubling to
  15 s) for up to 2 minutes, so Ormo dedups by `jobId`.
- `queuedMs` is from receipt to start. `durationMs` is the run.

`ormo-probe selftest` runs the canaries and a ping to 1.1.1.1, and fails if any of them
fail, if the host's addresses can't be listed, or if NTP says the clock is
unsynchronised. It's for install scripts.

Hosting notes for `infra/probes`:
- The probe lists its own addresses over netlink, so a systemd
  `RestrictAddressFamilies=` needs `AF_NETLINK` as well as `AF_INET AF_INET6`.
  Without it, the probe refuses to take jobs.
- Ping runs unprivileged, so `net.ipv4.ping_group_range` must include the service's
  group.
