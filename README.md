# glv — Grafana log viewer for the terminal

Prints the logs behind Grafana dashboards as bare lines, built for piping into
coding agents: metadata goes to stderr, stdout is just log lines, and noise
like timestamps is off by default.

> **Caveat emptor:** this is vibe-coded slop — written entirely by an LLM
> agent. It's verified to work against a real Grafana 13 instance with Loki
> datasources and has an offline test suite, but no human has code-reviewed
> it. Read it before you trust it.

## Setup

```sh
go install github.com/mikolysz/grafana-log-viewer/cmd/glv@latest
glv set-url https://grafana.example.com
```

The URL is stored in `$XDG_CONFIG_HOME/glv/config.json` (default
`~/.config/glv/config.json`); the `GRAFANA_URL` env var overrides it when
set.

Auth is the `grafana_session` cookie, read straight from your browser's
cookie store ([kooky](https://github.com/browserutils/kooky): Safari,
Firefox, Chrome, Edge, …) — being logged in to Grafana in your browser is
all it takes. Grafana rotates session tokens frequently (every 10 minutes
with Grafana's default `token_rotation_interval_minutes`), so glv re-reads
the store on every run rather than caching a value.

When several browsers hold a `grafana_session`, candidates are tried
freshest first (Grafana refreshes the cookie's expiry at every rotation,
so the latest expiry marks the most recently used session); if Grafana
rejects one with 401, the same request is retried with the next — no
extra validation requests. Chromium-family stores (Chrome, Edge, Brave,
…) are only opened when no other browser has a working session, because
decrypting their cookie values reads an OS-keystore key that can pop a
one-time Keychain/keyring prompt. Pass
`--browser safari` (or `firefox`, `chrome`, `chromium`, `edge`, …; env
`GLV_BROWSER`) to pin one store. Set `GRAFANA_SESSION` to a cookie value
to bypass browser stores entirely — note token rotation makes a copied
value go stale quickly while the browser keeps using the session.

## Usage

```sh
glv orgs                      # orgs you belong to: id, name
glv ls                        # dashboards across all orgs: org, uid, folder/title
glv panels <dash>             # logs panels of a dashboard: panel, datasource uid, query
glv logs <dash>               # print logs from a dashboard's logs panels
glv query --org 2 --ds UID 'LogQL'   # raw query against a datasource
glv set-url <url>             # save the Grafana instance URL to the config file
```

`<dash>` is a dashboard UID, exact title, or case-insensitive title substring;
ambiguous matches list the candidates. Dashboards are searched across every
org you belong to (narrow with `--org`).

Useful `logs`/`query` flags:

- `--since 30m|2h|3d|RFC3339` (default 1h), `--until` (default now)
- `--until latest` anchors the range to the newest ingested line instead of
  the wall clock — useful when the log source's clock is skewed or the
  stream went quiet a while ago
- `-g/--grep <regex>` keep only matching lines, filtered server-side (LogQL
  `|~`), so you don't pull lines down just to discard them
- `-n/--limit` max lines per query (default 100 — keep it small for agents);
  when the range holds more, you get the newest N
- `-t/--timestamps` prefix lines with UTC timestamps
- `-l/--labels` prefix lines with stream labels
- `--panel <substr>` pick one panel; `--var name=value` override a dashboard
  template variable (saved dashboard values are used otherwise; override text
  is substituted verbatim, so it can be a regex)

Template variables are interpolated the way Grafana's Loki datasource does
it: multi-value selections are regex-escaped and joined with `|`, `$__all`
becomes `.+`, and the `${var:regex}`, `${var:pipe}`, `${var:raw}` and
`${var:csv}` formats are honored (other formats are an error rather than a
silently wrong query). When a dashboard has several logs panels, stdout is
still nothing but log lines — per-panel line counts go to stderr.

An empty result is never a dead end: if the range has no lines but older
ones exist, glv says so on stderr with the newest available timestamp.

## Development

`go test ./...` runs entirely offline against a fake Grafana server — no
instance, cookies, or network needed.
