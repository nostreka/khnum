# Khnum

Khnum runs one HTTP check from a local JSON file. It needs no database,
account or background service. The CLI and example use only the Go standard
library (Go 1.23 or later).

## Try it locally

From the repository root, build the CLI, run the tests and start the demo server.

```sh
go build -trimpath -o khnum .
go test ./...
go run ./examples/probe
```

In another terminal, run either command from the same directory.

```sh
./khnum examples/check.json
./khnum -json examples/check.json
```

Each invocation makes a fresh GET. To try the failure cases, change the path
in a copy of [the example](examples/check.json). Stop the demo with Ctrl+C.

| Path | HTTP status | Outcome | Exit |
| --- | --- | --- | --- |
| `/health` | 200 | `ok` | 0 |
| `/bad` | 200 | `unexpected_body` | 1 |
| `/gateway` | 502 | `unexpected_status` | 1 |
| `/slow` | No response within 1s | `timeout` | 1 |

## Define a check

Use a trusted local file. All fields are required.

- `host` identifies the machine. Give each new installation its own
  `installation` ID. `service` and `check` identify what you are testing.
- `url` is the HTTP or HTTPS source printed in both formats. Keep secrets
  out of the file. Credentials, query strings and fragments are unsupported.
  Khnum does not follow redirects.
- `expect` is the exact text to match after trimming surrounding whitespace
  from a 200 response. The body limit is 64 KiB before trimming.
- `timeout` covers the entire request including reading the body.
  `valid_for` sets how long the observation stays current after completion.
  Both take positive Go durations such as `500ms` or `2m`.

The CLI reports UTC start and finish times, expiry, the SHA-256 revision of
the file, and the HTTP status when available. `valid_until` applies to the
attempt. A timeout or read error leaves service health unknown. Even an
`ok` result confirms only the configured response.

Exit 1 also covers `read_error` and `body_too_large`. Exit 2 indicates a
usage, configuration or output error. Diagnostics go to stderr.
