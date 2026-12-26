---
name: peopleforce
description: Query and manage PeopleForce HR data (employees, leave requests, tasks, teams, org structure, recruitment) via the peopleforce CLI. Use whenever the user asks about employees, vacations/leave, HR tasks, teams, departments, or anything stored in PeopleForce.
---

# PeopleForce CLI

`peopleforce` is a command-line client for the PeopleForce HR API, built for
non-interactive use by agents.

## Setup

If `peopleforce` is not on PATH, it has to be installed first — ask the user
before installing software:

```bash
brew install infrabay/tap/peopleforce                                  # macOS, Linux
go install github.com/infrabay/peopleforce-cli/cmd/peopleforce@latest  # any OS with Go
```

Prebuilt binaries for Linux, macOS and Windows are on
https://github.com/infrabay/peopleforce-cli/releases. This skill may be
newer or older than the installed binary: `peopleforce commands` describes
exactly what the installed version supports.

## Auth

Requires an API token in `PEOPLEFORCE_API_KEY` (or a config-file profile). With
only a service account key, in `PEOPLEFORCE_V4_API_KEY`, read
[Which commands: v3 or v4](#which-commands-v3-or-v4) first.
Verify before doing work:

```bash
peopleforce auth status   # 0 = authenticated, 3 = missing/rejected key,
                          # 2 = the config file itself could not be read,
                          # 8 = the API could not be reached
```

`auth status` prints its envelope even when it exits non-zero: an unreadable
config reports `config_error`, an unreachable API `probe_error`, both
alongside `"authenticated": false`, so the diagnosis is machine-readable
exactly when something is broken.

A key passed in argv is visible to `ps`, to `/proc/<pid>/cmdline`, and to CI
logs under `set -x`. Use the environment variable, or pipe the key in with
the `-` sentinel:

```bash
pass show peopleforce | peopleforce auth login --api-key -     # persist it
pass show peopleforce | peopleforce employees list --api-key - # one-off
```

`--api-key -` and `--input -` both consume stdin, so combining them is a
usage error (exit 2), never a race for the same stream.

On v3, 401 and 403 mean different things and are worth reading carefully: 401
is a missing or invalid key, or a service account key, which only the `v4`
commands accept, while 403 means the key was recognized but the request
was refused — usually because API access is not enabled for that key, or the
caller's IP is outside the PeopleForce allowlist. A 403 on every endpoint with
a well-formed key is almost never the key itself, so do not send the user
hunting for a new token before checking the allowlist.

## Which commands: v3 or v4

There are two APIs with separate keys. Use the commands for the key you have:

- `PEOPLEFORCE_API_KEY` (Company API key): every command in this file that does
  not start with `v4`. The default, and the larger API.
- `PEOPLEFORCE_V4_API_KEY` (service account key): only `peopleforce v4 ...`.
  This is usually your own agent key, limited by PeopleForce roles.

With both, use v3 unless the user asks for v4. Never switch to the other key
to get around a v4 result that is empty or refused.

```bash
peopleforce v4 auth status    # also reports people_visible and people_count
peopleforce v4 commands       # the v4 command tree; `peopleforce commands` omits it
peopleforce v4 people list --status active --per-page 100 --all   # default status is all
peopleforce v4 people get 123                                     # includes custom fields
peopleforce v4 leave requests list --states pending
peopleforce v4 leave balances list --employee-ids 123
peopleforce v4 api ops        # every v4 operation
peopleforce v4 api call GET '/perform/objectives?states[]=opened' --all
```

- **Missing can mean not permitted.** People outside the key's roles are left
  out of lists and answer 404 one by one; fields the roles do not grant are
  absent, not `null`. `--jq '.data[] | {id, hired_on}'` prints an absent field
  as `null` too; `--jq '.data[] | has("hired_on")'` tells hidden from empty
  (`.data | ...` for a single person). `--fields` warns "matched no data" only
  when no returned item has the field. Say "not visible to this key" rather than "does not
  exist", and never write a value because a field looked empty.
- `"people_visible": false` means the key has no role, or the role covers
  nobody. Ask the user to have a PeopleForce admin fix it under Settings →
  Roles & permissions. These roles attach to the key, not to the user, so the
  user's own access says nothing about the key's.
- A v4 403 means that the key's roles lack a permission (Time off for leave).
  Service account keys have no IP allowlist.
- Curated v4 commands only read (people, leave, departments, divisions,
  locations, job-titles, job-levels, work-types). Writes go through
  `v4 api call`; preview with `--dry-run`. A termination or an activation needs `--yes`.
- With `v4 api call ... --all` the start page is `--page N`, not `page=` in the
  path. When resuming, keep the same `--per-page` / `per_page`.
- v4 timestamps are ISO 8601. In an `api call` path use `Z` or `%2B02:00`.
- v4 has no overtime, leave creation, teams or tasks. A 404 on a documented
  endpoint can also mean that it is not live yet.
- Exit 2 with "no v4 URL is set": the v3 URL is overridden (a mock or proxy).
  Ask the user for the v4 URL; do not unset the override.

## Output contract

- stdout: data only. JSON by default, always shaped `{"data": ..., "meta": {...}}`.
  Lists put pagination in `meta` (`page`, `pages`, `count`, `items`).
- stderr: diagnostics; errors are structured `{"error": {"type", "status", "message", "detail"}}`.
- Exit codes: `0` ok · `2` usage · `3` auth · `4` not found · `5` validation ·
  `6` rate-limited · `7` server error · `8` network · `9` a write got a 2xx
  answer that could not be read or rendered (the change may already be
  applied — do not blindly retry; check whether it was). Reads never exit 9:
  a GET whose body is cut off exits 8, one whose body is not JSON exits 7,
  and one whose output cannot be rendered (e.g. a `--jq` that does not fit
  the data) exits 2 — all safe to retry.

Trim tokens with the built-in jq (no external jq needed) or field projection:

```bash
peopleforce employees list --jq '.data[] | {id, email}'
peopleforce employees list --fields id,full_name,email
peopleforce employees get 123 --jq .data.email --raw   # -r: strings without quotes
```

When both are given, `--jq` wins and `--fields` is ignored. An invalid `--jq`
(syntax or an unknown function) exits 2 before any request is sent. A `--fields`
name that matches nothing in the response is reported on stderr — the data
still renders, so check stderr rather than assuming empty objects mean empty
records. Note `--jq` produces JSON regardless of `--output`.

Other globals: `--timeout` (default 30s), `--verbose` (log requests and
retries to stderr). `--output ndjson` omits `meta`; `--all` replaces
`meta.page` with `meta.fetched`. Control characters in API data are escaped
in JSON output and stripped from `table`/`--raw`, so they never reach a
terminal raw.

## Discovering commands

```bash
peopleforce commands              # v3 command tree as JSON, one call
peopleforce api ops               # all ~285 API operations (method, path)
peopleforce api describe GET /employees   # params/body schema of one op
```

Curated commands cover employees, leave, overtime, tasks, teams, departments,
divisions, locations, positions, holidays, calendars, termination reference
data, webhooks. Every
other endpoint is reachable through the escape hatch:

```bash
peopleforce api call GET '/recruitment/vacancies?page=1'
peopleforce api call POST /working_patterns --set name="4-day week"
```

`api call` applies the same `--yes` guard as the curated commands, also wants
`--yes` for a write that `api ops` does not list, and rejects TRACE and a path
with a `.` or `..` segment (exit 2). Any write with an encoded slash (`%2F`,
`%5C`) in its path needs `--yes`, also when it comes from an ID such as `1/2`.

## Common recipes

```bash
# Active employees (repeatable ID filter)
peopleforce employees list --status active --ids 12 --ids 14

# Everyone hired this year, all pages, id+email only
peopleforce employees list --hired-on-gte 2026-01-01 --all --jq '.data[] | {id, email}'

# One employee with leave balances
peopleforce employees get 123
peopleforce employees leave-balances 123

# Team membership — read it from the LIST; there is no GET /teams/{id} (404),
# and an employee record has no team field (only department/division/position).
# team_lead sits OUTSIDE team_members, so include it or you lose one person.
peopleforce teams list --jq '.data[] | select(.name == "Platform") |
  [.team_lead.email] + [.team_members[].user.email] | .[]' --raw

# Pending leave requests / create a leave request
peopleforce leave requests pending
peopleforce leave requests create --set employee_id:=7 --set leave_type_id:=2 \
  --set starts_on=2026-08-01 --set ends_on=2026-08-05

# Upload a document
peopleforce employees documents upload 42 --document @contract.pdf \
  --name "Contract" --document-folder-id 3

# Bulk-update many employees in ONE run (NDJSON in, NDJSON report out)
printf '%s\n' \
  '{"id": 101, "set": {"github": "octocat"}}' \
  '{"id": 102, "set": {"github": "octocat"}}' \
  | peopleforce employees bulk-update --input -
# report line per record: {"id":101,"ok":true,"status":200,"data":{...updated record...}}
# "data" carries the updated record — no follow-up GETs needed to verify.
# exit 0 = all ok, 5 = some failed; --dry-run previews the whole batch.
# 8 / 9 = aborted on a network error / an unreadable answer: the last report
# line has "ok": false, and on 9 that record may still have been applied.
```

## Custom fields: write flat, read nested

Custom fields are WRITTEN as flat top-level keys by `internal_name`, but READ
back under `.data.fields.<internal_name>.value` (there is no `custom_fields`
key). Round-trip:

```bash
peopleforce employee-fields list --jq '.data[] | {internal_name, name, type}'  # find internal_name
peopleforce employees update 101 --set github=octocat                        # write: flat key
peopleforce employees get 101 --jq '.data.fields.github.value' --raw          # read: nested
```

Note: `employees list` returns a slim record without `fields`. Name the custom
fields you need with `--include-fields` (repeatable), or use `employees get`:

```bash
peopleforce employees list --all --include-fields github --jq '.data[] | {id, github: .fields.github.value}'
```

`--created-at-*` and `--updated-at-*` filters take Unix epoch seconds, not
dates; the API rejects anything else. `--hired-on-*` and other date filters
take `YYYY-MM-DD`.

## Writing data

- Request bodies: typed flags for simple fields, `--set key=value` /
  `--set key:=json` for anything, `--input @file.json` or `--input -` (stdin)
  for whole bodies. Dots nest: `--set address.city=Kyiv`. `--input` must be
  exactly one JSON object — `null`, an array, or anything after the object
  is a usage error (exit 2) and nothing is sent.
- Always preview mutations first with `--dry-run` (prints method/URL/body,
  sends nothing). `auth login --dry-run` names the profile and config path
  and never prints the key.
- Guarded operations (deletes, `employees terminate` and `activate`,
  `webhooks create` and the `/employees/.../bulk` PATCHes) require `--yes` in non-interactive mode — there are no interactive prompts without a TTY.
- An employee update that sets `access` or a termination field (`--set`,
  `--input`, `bulk-update`, `api call`) can lock out or terminate the person,
  so it needs `--yes` too, and so does `employees create` with `access`, which
  lets the person sign in; `api describe PUT /employees/{id}` lists these
  `guarded_fields`. `--dry-run` works without it. Do not add `--yes` just because a command exited 2:
  tell the user what it would do and ask first. To terminate someone, use
  `employees terminate`.

## Pagination and limits

- Lists take `--page N` (page size is fixed server-side). `--all` follows
  every page (capped by `--max-pages`, default 20, minimum 1); empty results
  are `[]`.
- An `--all` run that fails partway still hands over what it collected: the
  pages already fetched are on stdout with `"truncated": true` and
  `"next_page": N` in `meta`, and the exit code is the failure's own: 8 for
  a transport error, 7 for a 5xx or for a later page that is not a list
  (`null`, an object, an empty or non-JSON body) or is empty while its own
  metadata says more pages follow. Keep that data and re-run with
  `--all --page N` for the rest — the two results concatenate. Only a run
  whose first request failed prints nothing. If the endpoint turns out to
  ignore `?page=` (later pages replay page 1), the replays are dropped, and
  the result is marked truncated (exit 0) when the metadata says more pages
  exist than could be kept. `--output ndjson`, `table` and `--jq` drop `meta`, so truncation is
  invisible there. `--max-pages` limits pages fetched by that
  run, not the page number, and a run cut short by the cap carries the same
  `"truncated"` / `"next_page"` markers while exiting 0. Under the default
  `--output json`, treat the absence of those markers — not the exit code —
  as proof a list is complete; under any other output there is no completeness
  signal on stdout at all, so use json when it matters.
- Team membership comes only from `teams list` (no GET /teams/{id}), and
  `teams create` cannot set members — use `teams members add`.
- 429 rate limits are retried automatically (honoring Retry-After of up to
  60 seconds) up to `--max-retries` (default 3); exhaustion, or a server
  asking to wait longer than 60s, exits with code 6 and the error quotes the
  server's Retry-After — wait that long before trying again. Transient 5xx
  are retried only for idempotent methods — POSTs are never re-sent.

## Notes

- Meta commands (`commands`, `version`, `auth status`, `api ops/describe`)
  use the same `{"data": ...}` envelope and honor `--jq`/`--fields`.
  Plain-text exceptions: `config path`, `agents-md`, `skill install`.
- `--set key=value` sends a string; use `key:=7` / `key:=true` for typed
  JSON values (integers, booleans, arrays, objects).
- Multipart uploads have curated commands (`employees documents upload`,
  `recruitment candidates create`, `recruitment candidates documents upload`)
  — `api call` bodies are JSON-only.
