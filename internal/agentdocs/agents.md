# PeopleForce CLI

This environment has `peopleforce` — a CLI for the PeopleForce HR API
(employees, leave, tasks, teams, org structure, recruitment).

- Auth: `PEOPLEFORCE_API_KEY` env var; check with `peopleforce auth status`.
  401 = key missing/invalid; 403 = key recognized but refused, usually an IP
  outside the PeopleForce allowlist rather than a bad key (on v4: a missing
  role permission).
- If only `PEOPLEFORCE_V4_API_KEY` is set (a service account key), use the
  `peopleforce v4 ...` commands: `v4 auth status`, `v4 commands`,
  `v4 people list`, `v4 api call`. The key sees only what its roles allow, so
  missing people or fields can mean missing permission, not missing data.
- Output: JSON on stdout, always `{"data": ..., "meta": {...}}`; errors as
  JSON on stderr. Exit codes: 0 ok, 2 usage, 3 auth, 4 not found,
  5 validation, 6 rate-limit, 7 server, 8 network, 9 a write whose
  answer could not be read or rendered (it may have been applied — do not
  blindly retry).
- Discover: `peopleforce commands` (the v3 tree in one call; `v4 commands` for v4),
  `peopleforce api ops`, `peopleforce api describe GET /employees`.
- Any endpoint without a curated command: `peopleforce api call GET '/path?query'`.
- Filter output in-process: `--jq '.data[] | {id, email}'` or `--fields id,email`.
- Lists: `--page N` or `--all` (auto-paginate, `--max-pages` cap).
- Mutations: `--set key=value`, `--set key:=json`, `--input @file.json`;
  preview with `--dry-run`. Destructive ops need `--yes`, and so do
  `employees create` with `access`, employee updates that set `access` or a
  termination field, `api call` writes that
  `api ops` does not list, and writes with a slash or backslash in an ID: ask
  the user before adding it.

Example:

```bash
peopleforce employees list --status active --jq '.data[] | {id, email}'
```
