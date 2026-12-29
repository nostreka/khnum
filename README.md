# Khnum

Khnum runs trusted, locally defined HTTP health checks from the CLI or through
a loopback-only local panel backed by SQLite. It needs no external database,
account or cloud service.

## Try it locally

From the repository root, build the binary, run the tests and start the demo
probe server:

```sh
go build -trimpath -o khnum .
go test ./...
go run ./examples/probe
```

### Run one check from the CLI

In another terminal, run either command from the same directory:

```sh
./khnum examples/check.json
./khnum -json examples/check.json
```

Each invocation makes a fresh GET. To try the failure cases, change the path
in a copy of [examples/check.json](examples/check.json). Stop the demo with
Ctrl+C.

| Path | HTTP status | Outcome | Exit |
| --- | --- | --- | --- |
| `/health` | 200 | `ok` | 0 |
| `/bad` | 200 | `unexpected_body` | 1 |
| `/gateway` | 502 | `unexpected_status` | 1 |
| `/slow` | No response within 1s | `timeout` | 1 |

### Run the local health panel

Start the loopback panel with periodic checks and SQLite persistence:

```sh
./khnum serve -config examples/panel.json -db /tmp/khnum.db -listen 127.0.0.1:8090
```

Khnum prints the listening address and a random session token to stderr (or
writes the token to a mode-0600 file with `-token-file PATH`, and an optional
read-only token with `-read-only-token-file PATH`). Open
`http://127.0.0.1:8090/` in your browser and sign in with the token, or query
the JSON API directly with a Bearer token:

```sh
curl -H "Authorization: Bearer <token>" "http://127.0.0.1:8090/api/overview?scope=public-services"
```

### Trigger a fresh recheck and return to the result

From the panel, click **Recheck** on any check row to run a fresh measurement
(distinct from **Refresh view**, which only reloads stored results). Repeated
clicks while a recheck is running join the same operation, and the operation
persists in SQLite after closing the tab.

From the CLI or API:

```sh
./khnum recheck -server http://127.0.0.1:8090 -token-file /tmp/khnum.token web-readiness
./khnum recheck -server http://127.0.0.1:8090 -token-file /tmp/khnum.token -list
./khnum recheck -server http://127.0.0.1:8090 -token-file /tmp/khnum.token -id <operation-id>
```

```sh
curl -X POST -H "Authorization: Bearer <token>" -H "Content-Type: application/json" \
  -d '{"check_id":"web-readiness"}' "http://127.0.0.1:8090/api/rechecks"
curl -H "Authorization: Bearer <token>" "http://127.0.0.1:8090/api/rechecks"
```

On-demand rechecks enforce declared targets only (rejecting client-supplied URLs
and unknown fields), no redirects, DNS-resolved target address validation
(blocking unspecified, multicast and link-local addresses, plus optional
`allowed_cidrs`), timeout/body-size/concurrency limits (`recheck` config block),
optional `response_fields` extraction for JSON probes, and read-only token
enforcement (`403 Forbidden`).

The example configuration in [examples/panel.json](examples/panel.json) defines
three scopes:

- `public-services` — 4 checks hitting `/health`, `/gateway`, `/bad` and `/slow`, plus 2 declared unmonitored items
- `core-web` — 1 healthy check (`/health`) plus 1 unmonitored item
- `new-site` — an empty scope (`0` checks), which never reports healthy

## Scope health rules

- **Healthy** requires a non-empty scope, zero open problems, and a fresh `ok`
  observation for every required check in the selected scope.
- **Empty scopes, stale samples, late out-of-order samples and re-fetched
  samples** never produce a healthy verdict. `valid_until` is computed from the
  measurement time (`measured_at + valid_for`), never extended by re-fetching.
- **Restart and source loss**: observations, last confirmed results and open
  problems persist in SQLite. Losing the source (`timeout` / `read_error`) or
  restarting Khnum keeps the last confirmed state, timestamp and any open
  problem until a newer, fresh `ok` observation arrives.
- **Loopback and browser protection**: `khnum serve` refuses non-loopback
  listen addresses, requires a valid `HttpOnly; SameSite=Strict` session cookie
  or `Authorization: Bearer` token, rejects foreign `Host`, `Origin` and
  cross-origin/same-site `Sec-Fetch-Site` requests, never follows redirects and
  never accepts target URLs from the browser or API.

## Define a check

Use a trusted local JSON file. All fields are required.

- `host` identifies the machine. Give each new installation its own
  `installation` ID. `service` and `check` identify what you are testing.
- `url` is the HTTP or HTTPS source printed in both formats. Keep secrets
  out of the file. Credentials, query strings and fragments are unsupported.
  Khnum does not follow redirects.
- `expect` is the exact text to match after trimming surrounding whitespace
  from a 200 response. The body limit is 64 KiB before trimming.
- `timeout` covers the entire request including reading the body.
  `valid_for` sets how long the observation stays current after measurement.
  In panel configurations, `interval` sets how often Khnum polls the check.
  All take positive Go durations such as `500ms` or `20s`.

Exit 1 from the single-check CLI also covers `read_error` and `body_too_large`.
Exit 2 indicates a usage, configuration or output error. Diagnostics go to
stderr.

## Test Gatus snapshots offline

Run `go test -run Gatus -v .` to exercise the sample adapter without a running
Gatus instance. The CLI and scheduler still run local HTTP checks only.

`ReadGatus` takes a JSON array from `/api/v1/endpoints/statuses`, a public
source identifier, the receipt time and explicit bindings. Each endpoint key
maps to one check ID and one host, installation, service and check tuple.
The newest result by source timestamp determines the sample. A failed check
without details reports `gatus_failed` without guessing a cause. Missing
endpoints, empty histories and incomplete results produce gaps. Only samples
go to `RecordSample`, so fetching a snapshot again cannot renew a result.
