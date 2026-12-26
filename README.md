# peopleforce-cli

[![test](https://github.com/infrabay/peopleforce-cli/actions/workflows/test.yml/badge.svg)](https://github.com/infrabay/peopleforce-cli/actions/workflows/test.yml)
[![release](https://img.shields.io/github/v/release/infrabay/peopleforce-cli)](https://github.com/infrabay/peopleforce-cli/releases)
[![license](https://img.shields.io/github/license/infrabay/peopleforce-cli)](LICENSE)

A command-line client for the [PeopleForce](https://peopleforce.io) HR API,
designed to be driven by AI agents (Claude Code, Codex) as comfortably as by
humans.

> This is an independent, community project. It is not affiliated with,
> endorsed by, or supported by PeopleForce.

```bash
peopleforce employees list --status active --jq '.data[] | {id, email}'
peopleforce leave requests pending
peopleforce api call GET '/recruitment/vacancies?page=1'
```

## Install

Homebrew (macOS, Linux):

```bash
brew install infrabay/tap/peopleforce
```

The cask needs Homebrew 6.0.13 or newer; run `brew update` if it fails to
load.

With Go (the version in `go.mod` or newer):

```bash
go install github.com/infrabay/peopleforce-cli/cmd/peopleforce@latest
```

Or download a binary for Linux, macOS or Windows from
[Releases](https://github.com/infrabay/peopleforce-cli/releases) and check it
against the `*_checksums.txt` file published with it.

From source:

```bash
git clone https://github.com/infrabay/peopleforce-cli && cd peopleforce-cli
make build          # ./peopleforce
make install        # into GOPATH/bin
```

## Auth

Get an API token in PeopleForce (Settings → Integrations → API) and either:

```bash
export PEOPLEFORCE_API_KEY="pf_..."          # recommended for agents/CI
# or persist it:
peopleforce auth login --api-key "pf_..."    # ~/.config/peopleforce/config.toml
peopleforce auth status                      # verify: source + live probe
```

An API key in argv is world-readable through `/proc/<pid>/cmdline`, shows up
in `ps` and in CI logs under `set -x`, so `--api-key -` reads it from stdin
instead (same `-` sentinel as `--input`):

```bash
pass show peopleforce | peopleforce auth login --api-key -
pass show peopleforce | peopleforce employees list --api-key -
```

`--api-key -` and `--input -` would consume the same stream, so using both is
a usage error (exit 2). There is no interactive prompt: a TTY prompt would
break the non-interactive contract agents rely on.

Precedence: `--api-key` flag > `PEOPLEFORCE_API_KEY` > config file profile
(`--profile` / `PEOPLEFORCE_PROFILE`). Naming a profile that does not exist is
an error when nothing else supplies a key, and a stderr warning when the key
came from the flag or the environment — a typo must not quietly run against
whichever tenant the environment happens to hold, but it also must not veto a
key that outranks the config file. `PEOPLEFORCE_API_URL` overrides the
base URL, which must not contain `?` or `#`.
`auth status` emits its JSON envelope even when it fails — a config
file it cannot parse is reported as `config_error` with
`"authenticated": false` (exit 2), and a probe that cannot reach the API as
`probe_error` (exit 8), which is precisely when a self-diagnosing agent needs
it.

A service account key is not a v3 key: it goes into `PEOPLEFORCE_V4_API_KEY`,
see the next section.

## Service accounts (API v4): one key per agent

A v3 Company API key has few restrictions of its own. The Company API v4 takes
**service account** keys instead, which can do only what their PeopleForce
roles allow, so every person can give their AI agent its own limited key. Use
them with the `peopleforce v4` commands; everything else in this README is v3,
which stays the default. An agent may hold only a v4 key.

```bash
export PEOPLEFORCE_V4_API_KEY="..."                 # or persist it:
pass show peopleforce-v4 | peopleforce v4 auth login --api-key -
peopleforce v4 auth status                          # does the key work, and whom does it see?

peopleforce v4 people list --status active --per-page 100 --all
peopleforce v4 people get 123
peopleforce v4 leave requests list --states pending
peopleforce v4 leave balances list --employee-ids 123
peopleforce v4 commands                             # the v4 command tree as JSON
peopleforce v4 api ops                              # all ~75 v4 operations
peopleforce v4 api call GET '/perform/objectives?states[]=opened' --all
```

### Set up a key for a person's agent

A PeopleForce admin does this once per person. API keys need the Professional
plan or a trial; if the **Service account** type is missing, PeopleForce
support has to enable it.

1. **Settings → API keys → Generate API key**, type **Service account**. Name
   it after the person and the agent. The key is shown once.
2. **Settings → Roles & permissions**, add a role of type **Service account**.
3. Under **Who is assigned this role?** select that key.
4. On the **People** tab, under **Whose data can members access?**, choose
   **Specific people** and add conditions that match only that person. The
   PeopleForce docs describe conditions such as "Department is Marketing", but
   no "self" or "direct reports" option, so check the result in step 5. Then
   choose what the role can see: **View** for the fields the agent needs,
   **Edit** only where it must write, **Time off** for leave. Leave the
   **Company** tab empty unless the agent manages org-structure lists.
5. Run `peopleforce v4 auth status` with the key before handing it over.
   `people_count` must be 1 for a role that covers one person; a higher number
   means the conditions match other people too. Then check that it is the right
   person: `peopleforce v4 people list --fields id,full_name`.

Service account roles attach to **keys, not to people**. They are separate from
the roles people have: an agent does not inherit its owner's permissions, and a
change to the owner's role does not change the agent. The key is not tied to
the person either, so disable it in **Settings → API keys** when they leave.
With one key and one role per person, that affects nobody else.

### What differs from v3

- **Missing can mean not permitted.** People outside the roles are left out of
  lists and answer 404 one by one; a field the roles do not grant is absent,
  not `null`. `--jq` prints an absent field as `null` too;
  `--jq '.data[] | has("x")'` tells the two apart. A key
  without a role authenticates, but gets empty people lists and 403 for leave.
  The CLI points at roles on stderr when a v4 result is empty.
- **Separate credentials, never mixed**: `PEOPLEFORCE_V4_API_KEY` and
  `PEOPLEFORCE_V4_API_URL`, or `v4_api_key` and `v4_api_url` in the same config
  profile. Under `v4`, `--api-key` and `--api-url` mean the v4 ones. When
  `PEOPLEFORCE_API_URL` or the profile's `api_url` is set and no v4 URL is, v4
  commands that use the API exit 2, also with `--dry-run`: a mock or proxy
  setup never reaches production by accident. A release without v4 support
  drops the v4 fields when its `auth login` rewrites the config file.
- **`auth status`** adds `people_visible`, and `people_count` when known. They
  do not change the exit code; `"people_visible": null` comes with a
  `people_error` and means that check failed.
- **Curated commands only read**: people, leave requests and balances,
  departments, divisions, locations, job titles, job levels and work types.
  Writes go through `v4 api call`; a termination, an activation and every DELETE need `--yes`.
- **Pages**: `--per-page` sets the page size, and `meta` has `per_page` instead
  of `items`. `meta.pages` and `meta.count` mirror v4's `total_pages` and
  `total_count`. `v4 api call GET ... --all` follows the same truncation
  contract as the curated lists; its start page is `--page N`, not `page=` in
  the path. Resume with the same page size, or records are skipped or repeated.
- **Filters**: `people list` returns every status by default, v3 only active
  people. `created_at` and `updated_at` take ISO 8601, not epoch seconds; in an
  `api call` path write the offset as `%2B02:00` or use `Z`.
- **Smaller API**: no overtime, leave creation, teams or tasks, and no lists of
  termination types and reasons. Some documented endpoints, such as locations
  and leave, may not be live yet and then answer 404.

## Output contract (for agents)

- **stdout**: data only. JSON by default, always `{"data": ..., "meta": {...}}`.
  Lists carry pagination in `meta` (`page`, `pages`, `count`, `items`).
- **stderr**: diagnostics only; errors are structured
  `{"error": {"type", "status", "message", "detail"}}` (plain sentences under
  `--output table`).
- **Exit codes**: `0` ok · `2` usage · `3` auth · `4` not found ·
  `5` validation · `6` rate-limited · `7` server error · `8` network ·
  `9` a write got a 2xx answer that could not be read or rendered (never
  safe to blindly re-run: the change may already be applied). Reads never
  exit 9: a GET whose 2xx body is cut off exits 8, one whose body is not JSON
  exits 7, and one whose output cannot be rendered (a `--jq` that does not
  fit the data, a closed stdout) exits 2 — all safe to retry. A non-2xx
  response keeps its own code even when its body is cut off, and an empty
  body, such as a 204, is not an error.
- Built-in filtering (no external jq): `--jq '.data[] | {id}'`, `--fields id,email`,
  `--raw`/`-r` for unquoted string output (like `jq -r`); with both, `--jq` wins.
  An invalid `--jq`, including an unknown function, exits 2 before any
  request is sent. Integers keep every digit, beyond 2^53 too.
- Other formats: `--output table` (humans), `--output ndjson` (streaming).
- Never interactive without a TTY. Guarded operations (deletes,
  `employees terminate` and `activate`, `webhooks create` and the
  `/employees/.../bulk` PATCHes) require `--yes`. So do `employees create` with
  `access`, an employee update that sets `access` or a termination field,
  whether through `--set`, `--input`, `bulk-update` or `api call`
  (`api describe PUT /employees/{id}` lists them as `guarded_fields`), an
  `api call` write that `api ops` does not list, and any
  write with an encoded slash (`%2F`, `%5C`) in its path, such as an ID `1/2`.
  Without `--yes` they exit 2 and send nothing; on a terminal they ask first.
  Every mutation supports `--dry-run`, which needs no `--yes`,
  including `auth login`, whose preview names the profile and config path but
  never shows the key.
- Lists: `--page N` (page size is fixed server-side) or `--all`
  (auto-paginates, capped by `--max-pages`, default 20; empty results are `[]`,
  never `null`). `--all` reports per-page progress on stderr, replaces
  `meta.page` with `meta.fetched` (the total it collected), and drops a page
  that merely replays the first page — a backend ignoring `?page=` never
  inflates the result silently. When the pagination metadata says more pages
  exist than the replay let it keep, the result is marked truncated (exit 0).
- An `--all` run that fails partway still writes the pages it did fetch to
  stdout, marked `"truncated": true` with `"next_page": N` in `meta`, while
  the exit code stays that of the failure and the error itself goes to
  stderr: 8 for a transport error, 7 for a 5xx, and 7 for a later page that
  is not a list (`null`, an object, an empty or non-JSON body) or is empty
  while its own metadata says more pages follow. Keep that partial result and
  re-run with `--all --page N` to fetch the rest; the two concatenate. A run
  whose first request fails writes nothing. `--page N` alongside `--all` is
  the start page and `--max-pages` (1 or more) caps how many pages that run
  fetches.
- The same `"truncated"` / `"next_page"` markers appear whenever `--max-pages`
  cuts a run short, which exits 0 because the cap is deliberate. Any `--all`
  envelope without them covered everything the endpoint had.
- Those markers live in `meta`, so they only exist under the default
  `--output json`. With `ndjson`, `table` or `--jq` there is no `meta`, and a
  run truncated by `--max-pages` also exits 0 — stdout and the exit code then
  look exactly like a complete run, and only the stderr note reveals the cap.
  Use `--output json` whenever completeness has to be verifiable.
- `--output ndjson` streams one compact data item per line and omits `meta`
  entirely; use the default `--output json` when you need pagination info.
- Terminal control characters in API data never reach the terminal raw: JSON,
  ndjson and `--jq` output escape them (`\u001b`, `\u009b`), and `table` and
  `--raw` strip them.
- Other globals: `--timeout` (default 30s) and `--verbose` (log requests and
  retries to stderr).
- 429s are retried automatically honoring `Retry-After` in both RFC forms
  (`--max-retries`, default 3) for waits of up to 60 seconds. A server that
  asks for longer gets no early retry: the run exits 6 and the error quotes
  its `Retry-After`. Transient 5xx responses are retried only for idempotent
  methods — a POST is never re-sent (duplicate-write risk).
- Meta commands (`commands`, `version`, `auth status`, `api ops/describe`)
  emit the same `{"data": ...}` envelope and honor `--jq`/`--fields`/`--output`.
  Plain-text exceptions: `config path`, `agents-md`, `skill install`.

### Discovery

```bash
peopleforce commands                        # v3 command tree as JSON, one call (`v4 commands` for v4)
peopleforce api ops                         # every API operation (~285)
peopleforce api describe GET /employees     # params & body schema of one op
peopleforce api call GET '/employees?page=2'  # raw escape hatch, still authed+normalized
```

Curated commands cover the core: employees (incl. salaries, documents, notes,
lifecycle), leave, overtime, tasks, teams, departments, divisions, locations,
positions, holidays, calendars, termination reference data, webhooks, plus the multipart recruitment
uploads (`recruitment candidates create`, `recruitment candidates documents
upload` — `api call` bodies are JSON-only). Everything else is reachable via
`api call`; illegal URL bytes in its path (spaces, non-ASCII) are
percent-encoded automatically while bracket keys pass through verbatim. A
path with a `.` or `..` segment (also as `%2e%2e`) is rejected with exit 2:
proxies resolve dot segments, so the request would not go where it says.

Team membership is read from `teams list`: the upstream API has no
`GET /teams/{id}` and an employee record carries no team field, so the list
response is the only source. `team_lead` sits outside `team_members`, so
collect both to get everyone.

### Agent skill

The repository ships an [Agent Skill](https://agentskills.io)
([`skills/peopleforce/SKILL.md`](skills/peopleforce/SKILL.md)) that teaches a
coding agent the auth flow, the output contract, exit codes and common
recipes. Install it the way your agent prefers.

Claude Code, as a plugin that stays up to date:

```text
/plugin marketplace add infrabay/peopleforce-cli
/plugin install peopleforce@peopleforce-cli
```

Codex, Cursor, Gemini CLI, GitHub Copilot and other agents that read Agent
Skills, with the [`skills`](https://github.com/vercel-labs/skills) installer:

```bash
npx skills add infrabay/peopleforce-cli
```

Or from the installed binary, which writes the copy matching its own version:

```bash
peopleforce skill install                  # .claude/skills/peopleforce/ in this project
peopleforce skill install --agent codex    # .agents/skills/peopleforce/ (Codex and others)
peopleforce skill install --global         # under your home directory instead
peopleforce agents-md                      # prints an AGENTS.md snippet
```

The skill only describes the CLI; the `peopleforce` binary itself still has
to be [installed](#install).

## Writing data

```bash
# typed flags for simple fields
peopleforce leave requests create --set employee_id:=7 --set leave_type_id:=2 \
  --set starts_on=2026-08-01 --set ends_on=2026-08-05

# --set key=value (string), key:=json (typed), dots nest
# custom fields are set flat by internal_name (see `peopleforce employee-fields list`)
peopleforce employees update 123 --set github=octocat --set address.city=Kyiv

# whole body from a file or stdin: exactly one JSON object, nothing after it
peopleforce employees create --input @new-employee.json

# file uploads
peopleforce employees documents upload 42 --document @contract.pdf \
  --name "Contract" --document-folder-id 3

# preview any mutation
peopleforce employees terminate 123 --effective-from 2026-08-01 \
  --termination-type-id 1 --termination-reason-id 4 --eligible-for-rehire --dry-run

# bulk-update: many employees in one run, NDJSON report with the updated
# records inline (no follow-up GETs), exit 5 if any record failed
peopleforce employees bulk-update --input @updates.jsonl        # {"id":..,"set":{..}} per line
peopleforce employees bulk-update --input @updates.jsonl --dry-run
```

Custom fields are written as flat top-level keys by `internal_name`
(`--set github=...`) but read back under `.data.fields.<internal_name>.value`;
look up internal names with `peopleforce employee-fields list`.

## Architecture

The binary never parses OpenAPI at runtime. A build-time generator
(`internal/gen`, using [pb33f/libopenapi](https://github.com/pb33f/libopenapi))
compiles the vendored OpenAPI 3.2 spec (`internal/spec/peopleforce-openapi.json`)
plus manual curation (`internal/spec/overrides.yaml`) into a static operation
table (`internal/registry/registry.gen.go`). API v4 has its own spec, overrides
and table next to them. The cobra command tree, flags and
help are built from that table; a generic HTTP layer executes operations.

Why no SDK codegen: the published spec has been wrong about responses
(missing schemas, wrong content types), so responses are passed through as
JSON and normalized by shape, not by spec. Wire-level quirks are handled
explicitly and pinned by tests:

- Literal bracket query params (`ids[]=1&ids[]=2`, `hired_on[gte]=...`) —
  never sanitized or percent-encoded (`internal/httpx/query.go`).
- Multipart uploads, `update_avatar`'s base64 data-URI JSON, DELETE with body.
- All six response envelope shapes normalize into `{data, meta}`
  (`internal/envelope`).

## Updating the API spec

```bash
make update-spec
```

PeopleForce publishes no spec download, so `internal/specfetch` extracts the
v3 and v4 documents embedded in the API reference pages of
[developer.peopleforce.io](https://developer.peopleforce.io). Review the diff
of `testdata/golden/` (`commands.json` for v3, `commands-v4.json` for v4) — it
shows exactly which operations, parameters, and flags changed. New endpoints appear in `api ops`/`api call`
automatically; promote them to curated commands in
`internal/spec/overrides.yaml` or `overrides-v4.yaml` when needed. A new
termination or bulk write fails the generator until it has an explicit
`destructive:` decision there.

## Development

```bash
make generate   # specs + overrides → registries + golden snapshots
make test       # go vet + unit + E2E (httptest) tests
```

See [CONTRIBUTING.md](CONTRIBUTING.md) for the full workflow and
[SECURITY.md](SECURITY.md) for reporting vulnerabilities.

## License

[MIT](LICENSE) © infrabay.

`internal/spec/peopleforce-openapi.json` and `peopleforce-openapi-v4.json` are
PeopleForce's published API descriptions, vendored so builds are reproducible;
only the `/api/public/v3` or `/api/v4` prefix is moved from the paths to the
server URL. They belong to PeopleForce and are not covered by this repository's
license.
