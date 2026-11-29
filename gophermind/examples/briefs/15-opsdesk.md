---
spec_version: "2.0"
id: gm-2026-11-29-001
title: opsdesk
language: go
base_branch: main
work_branch: gm/opsdesk
landing: commit
on_ambiguity: halt
milestone_approvals: true
secrets:
  - name: INGEST_SIGNING_KEY
    purpose: HMAC key that signed event batches are checked against
  - name: API_ADMIN_TOKEN
    purpose: Bearer value required by every changing request to the service
  - name: NOTIFY_WEBHOOK_URL
    purpose: Address that escalation notices are posted to; it carries a credential
env:
  - name: OPSDESK_DATA
    purpose: Directory that holds the incident log
    default: ./opsdesk-data
  - name: LISTEN_ADDR
    purpose: HTTP listen address
    default: 127.0.0.1:8480
  - name: ESCALATE_AFTER
    purpose: Age at which an open critical incident is escalated, as a Go duration
    default: 15m
  - name: NOTIFY_RETRIES
    purpose: Number of extra delivery attempts for a failed notice, 0 to 5
    default: "3"
  - name: LOG_LEVEL
    purpose: Log level, one of debug, info, warn, error
    default: info
  - name: OPSDESK_SERVER
    purpose: Base address of the service, used by the opsctl client
network:
  - host: example.com
    purpose: Reachability check during the build
    critical: true
  - host: hooks.example.com
    purpose: Escalation notices
    critical: false
  - host: "*.example.org"
    purpose: Alternative notice receivers
    critical: false
budget:
  max_context_tokens: 24000
  max_revisions: 4
---

## Overview

`opsdesk` collects operational events, groups them into incidents, escalates old critical incidents and reports on them. It is one service and command-line tool (`opsdesk`) and one HTTP client (`opsctl`). It exists to exercise every part of a brief and of the build: parsing, storage, signatures, an HTTP service, a background worker, retries, two binaries, private settings and exact output.

## Features

### Version and usage

- `opsdesk version` prints `opsdesk 1.0.0` and exits with code 0.
- `opsdesk` with no arguments, or with an unknown command, prints `usage: opsdesk <version|ingest|sign|verify|report|resolve|escalate|serve>` on standard error and exits with code 2.

### Read events

`opsdesk ingest` reads one JSON object per line from standard input and records each valid event.

- An event has the string fields `source`, `level`, `message` and `time`.
- `source` is 1 to 64 characters of `a-z`, `0-9` and `-`.
- `level` is exactly `info`, `warning` or `critical`.
- `message` is 1 to 500 characters after leading and trailing white space is removed.
- `time` is an RFC 3339 timestamp, stored in UTC.
- A line that is not valid JSON, has an unknown field, or breaks a rule above is rejected, and `line <n>: <reason>` is printed on standard error, counting lines from 1. The reason is one of `bad json`, `bad source`, `bad level`, `bad message` or `bad time`, checked in that order.
- Blank lines are skipped and counted in neither total.
- A line longer than 64 KiB is rejected with the reason `bad json`, and reading continues with the next line.
- At the end the command prints `accepted=<a> rejected=<r>`. It exits with code 0 when `r` is 0 and code 1 otherwise.
- Empty input prints `accepted=0 rejected=0`.

### Group events into incidents

- An accepted event whose `source` and `message` equal those of an open incident is added to it: the count grows by 1, the last-seen time becomes the later of the two, and the level becomes the higher of the two, ordered `info`, `warning`, `critical`.
- Any other accepted event opens a new incident with the next id: `INC-0001`, `INC-0002` and so on.
- Events matching a resolved incident open a new incident.
- `opsdesk resolve <id>` marks an open incident resolved and prints `resolved <id>`.
- Resolving an unknown id prints `opsdesk: no incident <id>` on standard error and exits with code 1.
- Resolving a resolved incident prints `opsdesk: <id> is already resolved` on standard error and exits with code 1.

### Keep a log

- Every change is appended as one JSON line to `incidents.log` in the directory named by `OPSDESK_DATA`, which is created with mode 0700 when missing. The file has mode 0600.
- Current state is rebuilt by replaying the log from the start.
- A final line with no newline is ignored, because it is a write that did not finish.
- Any other unreadable line stops the command with `opsdesk: corrupt log at line <n>` on standard error and exit code 1.
- Writers in one process are serialised, so concurrent requests cannot interleave lines.

### Report

- `opsdesk report` prints one line per incident, ordered by level from `critical` down, then by id: `<id> <status> <level> <source> x<count> <message>`.
- It then prints `open=<o> resolved=<r>`. With no incidents that is the only line: `open=0 resolved=0`.
- `--open` lists only open incidents; the totals line still counts all of them.
- `--json` prints one JSON object with the keys `incidents` (an array, never null) and `totals` (`open`, `resolved`).
- An unknown flag prints the usage line and exits with code 2.

### Sign and check batches

- `opsdesk sign` reads all of standard input and prints the lowercase hex HMAC-SHA256 of those bytes, keyed by `INGEST_SIGNING_KEY`.
- `opsdesk verify <hex>` reads standard input and prints `valid` with exit code 0 when the signature matches, or `invalid` with exit code 1.
- A signature that is not 64 hex characters is `invalid`. Comparison takes constant time.
- Both commands print `opsdesk: INGEST_SIGNING_KEY is not set` on standard error and exit with code 2 when the key is empty.

### Escalate

- `opsdesk escalate --now <RFC 3339>` escalates each open critical incident whose first-seen time is at least `ESCALATE_AFTER` before `--now` and which has not been escalated.
- Each one prints `escalated <id>` after its notice is delivered, in id order, followed by `escalated=<n>`.
- A notice is an HTTP POST to `NOTIFY_WEBHOOK_URL` with the JSON body `{"id":"<id>","source":"<source>","message":"<message>"}`.
- A transport error or a status of 500 or higher is retried up to `NOTIFY_RETRIES` more times, waiting 1s, 2s, 4s and so on. A status from 400 to 499 is not retried.
- A notice that is never delivered leaves the incident unescalated, prints `opsdesk: notify <id> failed` on standard error, and the command exits with code 1 after trying the others.
- The address is never printed or logged.
- An invalid `--now`, `ESCALATE_AFTER` or `NOTIFY_RETRIES` prints `opsdesk: bad <name>` on standard error and exits with code 2.

### Serve over HTTP

`opsdesk serve` listens on `LISTEN_ADDR` until it is interrupted.

- `GET /healthz` answers 200 with `ok`.
- `GET /v1/incidents` answers 200 with the same JSON as `report --json`; `?open=1` filters it.
- `POST /v1/events` takes the line format of `ingest` and a signature in the `X-Signature` header; a missing or wrong signature answers 401 and records nothing. Success answers 200 with `{"accepted":<a>,"rejected":<r>}`.
- `POST /v1/incidents/{id}/resolve` requires the header `Authorization: Bearer <API_ADMIN_TOKEN>`; without it the answer is 401. An unknown id answers 404 and a resolved one 409.
- A request body over 1 MiB answers 413. A wrong method answers 405. An unknown path answers 404.
- Errors are JSON: `{"error":"<text>"}`.
- A background worker runs the escalation once a minute with the current time and stops when the server stops.
- On an interrupt the server finishes requests in progress for up to 10 seconds, then exits with code 0.
- It refuses to start, with exit code 2, when `INGEST_SIGNING_KEY` or `API_ADMIN_TOKEN` is empty.

### Command-line client

- `opsctl list` prints the same lines as `opsdesk report`, taken from the service at `OPSDESK_SERVER`.
- `opsctl resolve <id>` sends the resolve request with `API_ADMIN_TOKEN` and prints `resolved <id>`.
- With `OPSDESK_SERVER` empty every command prints `opsctl: OPSDESK_SERVER is not set` on standard error and exits with code 2.
- A request that fails or answers other than 200 prints `opsctl: <error text>` on standard error and exits with code 1.
- Requests time out after 10 seconds.

## Architecture

- `cmd/opsdesk` and `cmd/opsctl` (package `main`): wiring only. Each reads settings from the environment, calls its `Run` function with an `io.Reader` and two `io.Writer` values, and exits with the returned code.
- `internal/event`: parsing and validation of one line, and reading a stream from an `io.Reader`. No files, no network.
- `internal/incident`: grouping, resolving and ordering. Pure functions over a state value.
- `internal/store`: the append-only log. The only package that writes files.
- `internal/sign`: signing and checking.
- `internal/notify`: delivery and retries, with the HTTP client and the wait function passed in.
- `internal/report`: text and JSON output to an `io.Writer`.
- `internal/api`: the HTTP handler and the worker, with the clock passed in.
- `internal/cli` and `internal/client`: the command logic of the two programs.

## Data

- `Event`: `Source string`, `Level string`, `Message string`, `Time time.Time`.
- `Incident`: `ID string`, `Status string` (`open` or `resolved`), `Level string`, `Source string`, `Message string`, `Count int`, `FirstSeen time.Time`, `LastSeen time.Time`, `Escalated bool`.
- `Totals`: `Open int`, `Resolved int`.

## Constraints

- Standard library only.
- Go 1.22 or later.
- `gofmt` clean and `go vet` clean.
- Tests are table driven and use `strings.NewReader`, `bytes.Buffer` and temporary directories.
- Tests call HTTP handlers with `httptest.NewRecorder` and use a fake transport for outgoing requests; they open no network connection.
- No test sleeps: the clock and the wait function are passed in.

## Out of scope

- A database, a web page, user accounts, TLS termination, email, and running two writers against one data directory.

## Acceptance

- `go build ./...` succeeds.
- `go vet ./...` reports nothing.
- `go test ./...` passes.
- `opsdesk version` prints `opsdesk 1.0.0`.
- `opsdesk nope` exits with code 2.
- `printf '' | OPSDESK_DATA="$(mktemp -d)" opsdesk ingest` prints `accepted=0 rejected=0`.
- `printf '{"source":"db","level":"critical","message":"disk full","time":"2026-01-02T03:04:05Z"}\n' | OPSDESK_DATA="$(mktemp -d)" opsdesk ingest` prints `accepted=1 rejected=0`.
- `printf 'oops\n' | OPSDESK_DATA="$(mktemp -d)" opsdesk ingest` prints `accepted=0 rejected=1`, prints `line 1: bad json` on standard error and exits with code 1.
- `OPSDESK_DATA="$(mktemp -d)" opsdesk report` prints `open=0 resolved=0`.
- `OPSDESK_DATA="$(mktemp -d)" opsdesk resolve INC-0001` exits with code 1.
- `printf 'hello' | INGEST_SIGNING_KEY=demo-key opsdesk sign` prints `716539aaecf2467fad8e6803563a732ac7b836abab9efceb610b8639bbe8b535`.
- `printf 'hello' | INGEST_SIGNING_KEY=demo-key opsdesk verify 00` prints `invalid` and exits with code 1.
- `OPSDESK_SERVER= opsctl list` exits with code 2.
