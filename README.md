# glv — Grafana log viewer for the terminal

Prints the logs behind Grafana dashboards as bare lines, built for piping into
coding agents: metadata goes to stderr, stdout is just log lines, and noise
like timestamps is off by default.

## Setup

```sh
go build -o glv .
export GRAFANA_URL=https://grafana.example.com
```

Auth is the `grafana_session` cookie, read straight from Safari's cookie
store — being logged in to Grafana in Safari is all it takes. Set
`GRAFANA_SESSION` to a cookie value to override (e.g. on machines without
Safari).

## Usage

```sh
glv orgs                      # orgs you belong to: id, name
glv ls                        # dashboards across all orgs: org, uid, folder/title
glv panels <dash>             # logs panels of a dashboard: panel, datasource uid, query
glv logs <dash>               # print logs from a dashboard's logs panels
glv query --org 2 --ds UID 'LogQL'   # raw query against a datasource
```

`<dash>` is a dashboard UID, exact title, or case-insensitive title substring;
ambiguous matches list the candidates. Dashboards are searched across every
org you belong to (narrow with `--org`).

Useful `logs`/`query` flags:

- `--since 30m|2h|3d|RFC3339` (default 1h), `--until` (default now)
- `-n/--limit` max lines per query (default 100 — keep it small for agents)
- `-t/--timestamps` prefix lines with UTC timestamps
- `-l/--labels` prefix lines with stream labels
- `--panel <substr>` pick one panel; `--var name=value` override a dashboard
  template variable (saved dashboard values are used otherwise)
