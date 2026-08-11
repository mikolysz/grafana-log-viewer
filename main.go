// glv is a CLI viewer for logs behind Grafana dashboards, designed for
// piping into coding agents: by default it prints bare log lines only,
// with metadata (matched dashboard, panel count, time range) on stderr.
//
// The instance URL comes from the GRAFANA_URL env var or the config file
// (`glv set-url`). Auth is a Grafana session cookie, read from the browser's
// cookie store or the GRAFANA_SESSION env var.
// Dashboards may live in different Grafana organizations; glv searches all
// orgs the user belongs to and targets one via the X-Grafana-Org-Id header,
// so it never mutates the session's active org.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/browserutils/kooky"
	_ "github.com/browserutils/kooky/browser/all" // register cookie store finders
	"github.com/urfave/cli/v3"
)

func main() {
	root := &cli.Command{
		Name:  "glv",
		Usage: "view logs behind Grafana dashboards (token-efficient, for piping to agents)",
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:    "browser",
				Usage:   "only read this browser's cookie store (safari, firefox, chrome, chromium, edge, ...)",
				Sources: cli.EnvVars("GLV_BROWSER"),
			},
		},
		Commands: []*cli.Command{
			orgsCmd(), lsCmd(), panelsCmd(), logsCmd(), queryCmd(), setURLCmd(),
		},
	}
	if err := root.Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "glv:", err)
		os.Exit(1)
	}
}

// ---------- config file ----------

// glvConfig is persisted as JSON at configPath(). It holds settings that
// would otherwise require an env var on every invocation; env vars still
// take precedence over it.
type glvConfig struct {
	URL string `json:"url"`
}

// configPath follows the XDG convention ($XDG_CONFIG_HOME, defaulting to
// ~/.config) even on macOS — like gh and most terminal tools — rather than
// ~/Library/Application Support, which is meant for GUI apps.
func configPath() (string, error) {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "glv", "config.json"), nil
}

// loadConfig returns the zero config when no file exists.
func loadConfig() (glvConfig, error) {
	var cfg glvConfig
	path, err := configPath()
	if err != nil {
		return cfg, err
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return cfg, nil
	}
	if err != nil {
		return cfg, err
	}
	if err := json.Unmarshal(b, &cfg); err != nil {
		return cfg, fmt.Errorf("bad config file %s: %w", path, err)
	}
	return cfg, nil
}

func setURLCmd() *cli.Command {
	return &cli.Command{
		Name:      "set-url",
		Usage:     "save the Grafana instance URL to the config file",
		ArgsUsage: "<url>",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			if cmd.NArg() != 1 {
				return fmt.Errorf("usage: glv set-url https://grafana.example.com")
			}
			raw := strings.TrimRight(cmd.Args().First(), "/")
			if u, err := url.Parse(raw); err != nil || u.Scheme == "" || u.Host == "" {
				return fmt.Errorf("%q is not an absolute URL (want e.g. https://grafana.example.com)", raw)
			}
			path, err := configPath()
			if err != nil {
				return err
			}
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			cfg.URL = raw
			b, err := json.MarshalIndent(cfg, "", "  ")
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return err
			}
			if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "saved Grafana URL %s to %s\n", raw, path)
			return nil
		},
	}
}

// ---------- Grafana client ----------

// client holds the session cookie once one is accepted; nextSession, when
// non-nil, is a lazy source of further browser-cookie candidates to try
// when Grafana rejects the current one.
type client struct {
	base        string
	session     string
	nextSession func() (string, error)
	hc          *http.Client
}

func newClient(ctx context.Context, cmd *cli.Command) (*client, error) {
	base := os.Getenv("GRAFANA_URL")
	if base == "" {
		cfg, err := loadConfig()
		if err != nil {
			return nil, err
		}
		base = cfg.URL
	}
	if base == "" {
		return nil, fmt.Errorf("no Grafana URL configured; run `glv set-url https://grafana.example.com` once, or set GRAFANA_URL")
	}
	base = strings.TrimRight(base, "/")
	c := &client{base: base, session: os.Getenv("GRAFANA_SESSION"), hc: &http.Client{Timeout: 60 * time.Second}}
	if c.session == "" {
		u, err := url.Parse(base)
		if err != nil {
			return nil, fmt.Errorf("bad GRAFANA_URL: %w", err)
		}
		if c.nextSession, err = sessionCandidates(ctx, u.Hostname(), cmd.String("browser")); err != nil {
			return nil, err
		}
	}
	return c, nil
}

// do performs an API request. orgID > 0 targets that organization via the
// X-Grafana-Org-Id header (honored for session auth; the Grafana frontend
// itself uses it, and it avoids switching the session's active org).
//
// Grafana uses 401 solely for a missing/invalid/expired session — missing
// permissions are 403 — so on 401 the same request is retried with the next
// browser-cookie candidate until one is accepted or the source runs dry.
func (c *client) do(ctx context.Context, method string, orgID int64, path string, body, out any) error {
	var payload []byte
	if body != nil {
		var err error
		if payload, err = json.Marshal(body); err != nil {
			return err
		}
	}
	for {
		if c.session == "" && c.nextSession != nil {
			s, err := c.nextSession()
			if err != nil {
				return err
			}
			c.session = s
		}
		var rdr io.Reader
		if payload != nil {
			rdr = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, c.base+path, rdr)
		if err != nil {
			return err
		}
		req.AddCookie(&http.Cookie{Name: "grafana_session", Value: c.session})
		if orgID > 0 {
			req.Header.Set("X-Grafana-Org-Id", strconv.FormatInt(orgID, 10))
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			return err
		}
		data, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			return err
		}
		switch {
		case resp.StatusCode == http.StatusUnauthorized && c.nextSession != nil:
			c.session = ""
		case resp.StatusCode == http.StatusUnauthorized:
			return fmt.Errorf("unauthorized: GRAFANA_SESSION is expired or invalid (Grafana rotates session tokens every ~10 minutes, so copied values die quickly); refresh it, or unset it to read the cookie from your browser")
		case resp.StatusCode >= 400:
			return fmt.Errorf("%s %s: HTTP %d: %s", method, path, resp.StatusCode, truncate(string(data), 300))
		default:
			return json.Unmarshal(data, out)
		}
	}
}

func truncate(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// ---------- browser cookie stores ----------

// chromiumFamily marks browsers whose cookie values are encrypted with an
// OS-keystore key; decrypting them can pop a Keychain/keyring prompt, so
// their stores are only opened when no other browser has a working session.
var chromiumFamily = map[string]bool{"brave": true, "chrome": true, "chromium": true, "edge": true, "opera": true}

// sessionCandidates returns a lazy source of grafana_session cookie values
// for host from the installed browsers' cookie stores (or just the one
// named by browser, if non-empty). Tiers load on demand: non-Chromium
// stores first, Chromium-family only if every earlier candidate was
// rejected. Within a tier, candidates come freshest-expiry-first —
// Grafana rewrites the cookie with max-age = login_maximum_lifetime at
// every token rotation, so the latest expiry marks the most recently used
// session. The source returns an error once exhausted.
func sessionCandidates(ctx context.Context, host, browser string) (func() (string, error), error) {
	stores := kooky.FindAllCookieStores(ctx)
	if browser != "" {
		var kept []kooky.CookieStore
		for _, st := range stores {
			if st.Browser() == browser {
				kept = append(kept, st)
			} else {
				st.Close()
			}
		}
		if len(kept) == 0 {
			return nil, fmt.Errorf("no %s cookie store found (--browser accepts e.g. safari, firefox, chrome, chromium, edge)", browser)
		}
		stores = kept
	}

	var tiers [2][]kooky.CookieStore
	for _, st := range stores {
		if chromiumFamily[st.Browser()] {
			tiers[1] = append(tiers[1], st)
		} else {
			tiers[0] = append(tiers[0], st)
		}
	}

	checked := map[string]bool{}
	tierIdx, found := 0, 0
	var queue []string
	return func() (string, error) {
		for len(queue) == 0 && tierIdx < len(tiers) {
			var cands []*kooky.Cookie
			for _, st := range tiers[tierIdx] {
				checked[st.Browser()] = true
				// kooky applies non-value filters before retrieving values,
				// so only name-matching cookies get decrypted.
				for cookie, err := range st.TraverseCookies(kooky.Name("grafana_session"), kooky.Valid) {
					if err != nil {
						continue
					}
					domain := strings.TrimPrefix(cookie.Domain, ".")
					if host == domain || strings.HasSuffix(host, "."+domain) {
						cands = append(cands, cookie)
					}
				}
				st.Close()
			}
			tierIdx++
			sort.Slice(cands, func(i, j int) bool { return cands[i].Expires.After(cands[j].Expires) })
			for _, cand := range cands {
				queue = append(queue, cand.Value)
			}
			found += len(cands)
		}
		if len(queue) == 0 {
			if found > 0 {
				return "", fmt.Errorf("found %d grafana_session cookie(s) for %s, but Grafana rejected them all; log in to Grafana in your browser again", found, host)
			}
			browsers := make([]string, 0, len(checked))
			for b := range checked {
				browsers = append(browsers, b)
			}
			sort.Strings(browsers)
			return "", fmt.Errorf("no grafana_session cookie for %s (checked: %s); log in to Grafana in your browser first, or set GRAFANA_SESSION", host, strings.Join(browsers, ", "))
		}
		s := queue[0]
		queue = queue[1:]
		return s, nil
	}, nil
}

// ---------- Grafana API types ----------

type userOrg struct {
	OrgID int64  `json:"orgId"`
	Name  string `json:"name"`
}

type dashHit struct {
	UID         string `json:"uid"`
	Title       string `json:"title"`
	FolderTitle string `json:"folderTitle"`
	orgID       int64
	orgName     string
}

type dashboard struct {
	Title      string  `json:"title"`
	Panels     []panel `json:"panels"`
	Templating struct {
		List []templateVar `json:"list"`
	} `json:"templating"`
}

type panel struct {
	Type       string           `json:"type"`
	Title      string           `json:"title"`
	Datasource json.RawMessage  `json:"datasource"`
	Targets    []map[string]any `json:"targets"`
	Panels     []panel          `json:"panels"` // panels nested inside collapsed rows
}

type templateVar struct {
	Name    string `json:"name"`
	Current struct {
		Value any `json:"value"`
	} `json:"current"`
}

// ---------- org / dashboard discovery ----------

func listOrgs(ctx context.Context, c *client) ([]userOrg, error) {
	var orgs []userOrg
	if err := c.do(ctx, "GET", 0, "/api/user/orgs", nil, &orgs); err != nil {
		return nil, err
	}
	return orgs, nil
}

// searchDashboards returns dashboards in the given org (or all of the user's
// orgs when orgID is 0), each hit annotated with its org.
func searchDashboards(ctx context.Context, c *client, orgID int64) ([]dashHit, error) {
	var orgs []userOrg
	if orgID > 0 {
		orgs = []userOrg{{OrgID: orgID}}
	} else {
		var err error
		if orgs, err = listOrgs(ctx, c); err != nil {
			return nil, err
		}
	}
	var all []dashHit
	for _, o := range orgs {
		var hits []dashHit
		if err := c.do(ctx, "GET", o.OrgID, "/api/search?type=dash-db&limit=1000", nil, &hits); err != nil {
			return nil, fmt.Errorf("org %d: %w", o.OrgID, err)
		}
		for i := range hits {
			hits[i].orgID = o.OrgID
			hits[i].orgName = o.Name
		}
		all = append(all, hits...)
	}
	return all, nil
}

// findDashboard matches needle against dashboards by UID, then exact title,
// then title substring (case-insensitive). Ambiguity is an error listing the
// candidates so the caller can narrow with --org or use the UID.
func findDashboard(ctx context.Context, c *client, orgID int64, needle string) (dashHit, error) {
	hits, err := searchDashboards(ctx, c, orgID)
	if err != nil {
		return dashHit{}, err
	}
	lower := strings.ToLower(needle)
	var exact, substr []dashHit
	for _, h := range hits {
		if h.UID == needle {
			return h, nil
		}
		title := strings.ToLower(h.Title)
		switch {
		case title == lower:
			exact = append(exact, h)
		case strings.Contains(title, lower):
			substr = append(substr, h)
		}
	}
	matches := exact
	if len(matches) == 0 {
		matches = substr
	}
	switch len(matches) {
	case 0:
		return dashHit{}, fmt.Errorf("no dashboard matches %q (try `glv ls`)", needle)
	case 1:
		return matches[0], nil
	default:
		var b strings.Builder
		fmt.Fprintf(&b, "%q matches %d dashboards, narrow with --org or use the UID:\n", needle, len(matches))
		for _, m := range matches {
			fmt.Fprintf(&b, "  org %d\t%s\t%s\n", m.orgID, m.UID, m.Title)
		}
		return dashHit{}, fmt.Errorf("%s", strings.TrimRight(b.String(), "\n"))
	}
}

func getDashboard(ctx context.Context, c *client, orgID int64, uid string) (*dashboard, error) {
	var resp struct {
		Dashboard dashboard `json:"dashboard"`
	}
	if err := c.do(ctx, "GET", orgID, "/api/dashboards/uid/"+uid, nil, &resp); err != nil {
		return nil, err
	}
	return &resp.Dashboard, nil
}

// logsPanels collects panels of type "logs", descending into rows.
func logsPanels(panels []panel) []panel {
	var out []panel
	for _, p := range panels {
		if p.Type == "logs" {
			out = append(out, p)
		}
		out = append(out, logsPanels(p.Panels)...)
	}
	return out
}

// ---------- template variable interpolation ----------

var varRefRe = regexp.MustCompile(`\$\{(\w+)(?::[^}]*)?\}|\$(\w+)|\[\[(\w+)\]\]`)

// dashVars builds the substitution map from the dashboard's saved variable
// values, with CLI --var overrides applied on top. Multi-values are joined
// with "|" and $__all becomes ".+" — Loki's regex-matcher conventions.
func dashVars(d *dashboard, overrides map[string]string) map[string]string {
	vars := map[string]string{}
	for _, v := range d.Templating.List {
		vars[v.Name] = formatVarValue(v.Current.Value)
	}
	for k, v := range overrides {
		vars[k] = v
	}
	return vars
}

func formatVarValue(v any) string {
	switch val := v.(type) {
	case string:
		if val == "$__all" {
			return ".+"
		}
		return val
	case []any:
		parts := make([]string, 0, len(val))
		for _, item := range val {
			s := fmt.Sprint(item)
			if s == "$__all" {
				return ".+"
			}
			parts = append(parts, s)
		}
		return strings.Join(parts, "|")
	default:
		return fmt.Sprint(v)
	}
}

// interp replaces $var, ${var}, ${var:format} and [[var]] references that
// have a known value; unknown references (e.g. $__interval, which Grafana's
// datasource backend interpolates from intervalMs) are left untouched.
func interp(s string, vars map[string]string) string {
	return varRefRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := varRefRe.FindStringSubmatch(m)
		name := sub[1] + sub[2] + sub[3] // exactly one group is non-empty
		if v, ok := vars[name]; ok {
			return v
		}
		return m
	})
}

// ---------- querying ----------

type entry struct {
	ts     time.Time
	line   string
	labels string
}

// resolveDS turns a panel/target datasource reference into the {uid, type}
// object /api/ds/query expects, resolving datasource template variables.
func resolveDS(raw any, vars map[string]string) (map[string]any, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		if strings.HasPrefix(v, "$") {
			if uid, ok := vars[strings.Trim(v, "${}")]; ok {
				return map[string]any{"uid": uid}, nil
			}
		}
		return nil, fmt.Errorf("unresolvable datasource reference %q", v)
	case map[string]any:
		ds := map[string]any{}
		for k, val := range v {
			ds[k] = val
		}
		if uid, ok := ds["uid"].(string); ok && strings.HasPrefix(uid, "$") {
			name := strings.Trim(uid, "${}")
			resolved, ok := vars[name]
			if !ok {
				return nil, fmt.Errorf("datasource variable $%s has no value", name)
			}
			ds["uid"] = resolved
		}
		return ds, nil
	default:
		return nil, fmt.Errorf("unrecognized datasource reference: %v", raw)
	}
}

// queryPanel runs all visible targets of a logs panel through /api/ds/query
// and returns the merged entries sorted by time.
func queryPanel(ctx context.Context, c *client, orgID int64, p panel, vars map[string]string, from, to time.Time, limit int64) ([]entry, error) {
	var panelDS any
	if len(p.Datasource) > 0 {
		if err := json.Unmarshal(p.Datasource, &panelDS); err != nil {
			return nil, err
		}
	}
	var queries []map[string]any
	for _, t := range p.Targets {
		if hide, _ := t["hide"].(bool); hide {
			continue
		}
		q := map[string]any{}
		for k, v := range t {
			q[k] = v
		}
		dsRef := q["datasource"]
		if dsRef == nil {
			dsRef = panelDS
		}
		ds, err := resolveDS(dsRef, vars)
		if err != nil {
			return nil, fmt.Errorf("panel %q: %w", p.Title, err)
		}
		if ds == nil {
			return nil, fmt.Errorf("panel %q: no datasource on panel or target", p.Title)
		}
		if expr, ok := q["expr"].(string); ok {
			q["expr"] = interp(expr, vars)
		}
		q["refId"] = string(rune('A' + len(queries)))
		q["datasource"] = ds
		q["maxLines"] = limit
		q["intervalMs"] = 60000
		q["maxDataPoints"] = 1000
		queries = append(queries, q)
	}
	if len(queries) == 0 {
		return nil, nil
	}
	return runQueries(ctx, c, orgID, queries, from, to)
}

func runQueries(ctx context.Context, c *client, orgID int64, queries []map[string]any, from, to time.Time) ([]entry, error) {
	body := map[string]any{
		"queries": queries,
		"from":    strconv.FormatInt(from.UnixMilli(), 10),
		"to":      strconv.FormatInt(to.UnixMilli(), 10),
	}
	var resp struct {
		Results map[string]struct {
			Error  string  `json:"error"`
			Frames []frame `json:"frames"`
		} `json:"results"`
	}
	if err := c.do(ctx, "POST", orgID, "/api/ds/query", body, &resp); err != nil {
		return nil, err
	}
	var entries []entry
	for refID, res := range resp.Results {
		if res.Error != "" {
			return nil, fmt.Errorf("query %s: %s", refID, res.Error)
		}
		for _, f := range res.Frames {
			entries = append(entries, frameEntries(f)...)
		}
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].ts.Before(entries[j].ts) })
	return entries, nil
}

type frame struct {
	Schema struct {
		Fields []struct {
			Name string `json:"name"`
			Type string `json:"type"`
		} `json:"fields"`
	} `json:"schema"`
	Data struct {
		Values [][]any `json:"values"`
	} `json:"data"`
}

// frameEntries extracts log entries from a dataframe: the time field carries
// the timestamp, the "Line" field (or first string field) the log line, and
// the "labels" field the stream labels. Frames without a time+string pair
// (e.g. metric frames) yield nothing.
func frameEntries(f frame) []entry {
	timeIdx, lineIdx, labelsIdx := -1, -1, -1
	for i, fl := range f.Schema.Fields {
		switch {
		case fl.Type == "time" && timeIdx < 0:
			timeIdx = i
		case fl.Name == "labels" && labelsIdx < 0:
			labelsIdx = i
		case fl.Type == "string" && (lineIdx < 0 || fl.Name == "Line"):
			lineIdx = i
		}
	}
	if timeIdx < 0 || lineIdx < 0 || timeIdx >= len(f.Data.Values) || lineIdx >= len(f.Data.Values) {
		return nil
	}
	times, lines := f.Data.Values[timeIdx], f.Data.Values[lineIdx]
	var out []entry
	for r := range times {
		ms, ok := times[r].(float64)
		if !ok || r >= len(lines) {
			continue
		}
		line, ok := lines[r].(string)
		if !ok {
			continue
		}
		e := entry{ts: time.UnixMilli(int64(ms)).UTC(), line: strings.TrimRight(line, "\n")}
		if labelsIdx >= 0 && labelsIdx < len(f.Data.Values) && r < len(f.Data.Values[labelsIdx]) {
			e.labels = compactLabels(f.Data.Values[labelsIdx][r])
		}
		out = append(out, e)
	}
	return out
}

func compactLabels(v any) string {
	m, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, k+"="+fmt.Sprint(m[k]))
	}
	return strings.Join(parts, ",")
}

// ---------- output ----------

func printEntries(entries []entry, showTS, showLabels bool) {
	w := os.Stdout
	for _, e := range entries {
		if showTS {
			fmt.Fprint(w, e.ts.Format("2006-01-02T15:04:05.000Z"), " ")
		}
		if showLabels && e.labels != "" {
			fmt.Fprint(w, "[", e.labels, "] ")
		}
		fmt.Fprintln(w, e.line)
	}
}

// ---------- CLI plumbing ----------

func orgFlag() cli.Flag {
	return &cli.IntFlag{Name: "org", Usage: "restrict to one Grafana org id"}
}

func timeFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "since", Value: "1h", Usage: "start of range: duration (30m, 2h, 3d) or RFC3339"},
		&cli.StringFlag{Name: "until", Value: "now", Usage: "end of range: now, duration, or RFC3339"},
		&cli.IntFlag{Name: "limit", Aliases: []string{"n"}, Value: 100, Usage: "max lines per query"},
		&cli.BoolFlag{Name: "timestamps", Aliases: []string{"t"}, Usage: "prefix each line with its UTC timestamp"},
		&cli.BoolFlag{Name: "labels", Aliases: []string{"l"}, Usage: "prefix each line with its stream labels"},
	}
}

// parseWhen parses "now", a look-back duration (with day support: "3d"),
// or an RFC3339 timestamp.
func parseWhen(s string, now time.Time) (time.Time, error) {
	if s == "now" {
		return now, nil
	}
	if m := regexp.MustCompile(`^(\d+)d$`).FindStringSubmatch(s); m != nil {
		days, _ := strconv.Atoi(m[1])
		return now.Add(-time.Duration(days) * 24 * time.Hour), nil
	}
	if d, err := time.ParseDuration(s); err == nil {
		return now.Add(-d), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("cannot parse time %q (want duration like 30m/2h/3d, RFC3339, or now)", s)
}

func timeRange(cmd *cli.Command) (from, to time.Time, err error) {
	now := time.Now()
	if from, err = parseWhen(cmd.String("since"), now); err != nil {
		return
	}
	to, err = parseWhen(cmd.String("until"), now)
	return
}

func parseVarOverrides(kvs []string) (map[string]string, error) {
	out := map[string]string{}
	for _, kv := range kvs {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			return nil, fmt.Errorf("--var wants name=value, got %q", kv)
		}
		out[k] = v
	}
	return out, nil
}

// ---------- commands ----------

func orgsCmd() *cli.Command {
	return &cli.Command{
		Name:  "orgs",
		Usage: "list Grafana orgs you belong to (id, name)",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			c, err := newClient(ctx, cmd)
			if err != nil {
				return err
			}
			orgs, err := listOrgs(ctx, c)
			if err != nil {
				return err
			}
			for _, o := range orgs {
				fmt.Printf("%d\t%s\n", o.OrgID, o.Name)
			}
			return nil
		},
	}
}

func lsCmd() *cli.Command {
	return &cli.Command{
		Name:  "ls",
		Usage: "list dashboards across all orgs (org, uid, title)",
		Flags: []cli.Flag{orgFlag()},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			c, err := newClient(ctx, cmd)
			if err != nil {
				return err
			}
			hits, err := searchDashboards(ctx, c, int64(cmd.Int("org")))
			if err != nil {
				return err
			}
			for _, h := range hits {
				title := h.Title
				if h.FolderTitle != "" {
					title = h.FolderTitle + "/" + title
				}
				fmt.Printf("%d\t%s\t%s\n", h.orgID, h.UID, title)
			}
			return nil
		},
	}
}

func panelsCmd() *cli.Command {
	return &cli.Command{
		Name:      "panels",
		Usage:     "list the logs panels of a dashboard (panel, datasource, query)",
		ArgsUsage: "<dashboard title or uid>",
		Flags:     []cli.Flag{orgFlag(), &cli.StringSliceFlag{Name: "var", Usage: "override a template variable: name=value"}},
		Action: func(ctx context.Context, cmd *cli.Command) error {
			c, err := newClient(ctx, cmd)
			if err != nil {
				return err
			}
			overrides, err := parseVarOverrides(cmd.StringSlice("var"))
			if err != nil {
				return err
			}
			_, d, err := lookupDashboard(ctx, c, cmd, overrides)
			if err != nil {
				return err
			}
			vars := dashVars(d, overrides)
			for _, p := range logsPanels(d.Panels) {
				for _, t := range p.Targets {
					expr, _ := t["expr"].(string)
					ds := "-"
					if dsm, err := resolveDS(targetDS(t, p), vars); err == nil && dsm != nil {
						if uid, ok := dsm["uid"].(string); ok {
							ds = uid
						}
					}
					fmt.Printf("%s\t%s\t%s\n", p.Title, ds, interp(expr, vars))
				}
			}
			return nil
		},
	}
}

func logsCmd() *cli.Command {
	return &cli.Command{
		Name:      "logs",
		Usage:     "print logs from a dashboard's logs panels",
		ArgsUsage: "<dashboard title or uid>",
		Flags: append(timeFlags(),
			orgFlag(),
			&cli.StringFlag{Name: "panel", Usage: "only panels whose title contains this (case-insensitive)"},
			&cli.StringSliceFlag{Name: "var", Usage: "override a template variable: name=value"},
		),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			c, err := newClient(ctx, cmd)
			if err != nil {
				return err
			}
			overrides, err := parseVarOverrides(cmd.StringSlice("var"))
			if err != nil {
				return err
			}
			hit, d, err := lookupDashboard(ctx, c, cmd, overrides)
			if err != nil {
				return err
			}
			from, to, err := timeRange(cmd)
			if err != nil {
				return err
			}
			vars := dashVars(d, overrides)
			panels := logsPanels(d.Panels)
			if pf := strings.ToLower(cmd.String("panel")); pf != "" {
				var kept []panel
				for _, p := range panels {
					if strings.Contains(strings.ToLower(p.Title), pf) {
						kept = append(kept, p)
					}
				}
				panels = kept
			}
			if len(panels) == 0 {
				return fmt.Errorf("no logs panels matched in dashboard %q (see `glv panels %q`)", d.Title, hit.UID)
			}
			total := 0
			for _, p := range panels {
				entries, err := queryPanel(ctx, c, hit.orgID, p, vars, from, to, int64(cmd.Int("limit")))
				if err != nil {
					return err
				}
				if len(panels) > 1 {
					fmt.Printf("# panel: %s\n", p.Title)
				}
				printEntries(entries, cmd.Bool("timestamps"), cmd.Bool("labels"))
				total += len(entries)
			}
			fmt.Fprintf(os.Stderr, "glv: %q (org %d, uid %s), %d panel(s), %s..%s, %d lines\n",
				d.Title, hit.orgID, hit.UID, len(panels),
				from.UTC().Format(time.RFC3339), to.UTC().Format(time.RFC3339), total)
			return nil
		},
	}
}

func queryCmd() *cli.Command {
	return &cli.Command{
		Name:      "query",
		Usage:     "run a raw log query against a datasource (uids come from `glv panels`)",
		ArgsUsage: "<expr>",
		Flags: append(timeFlags(),
			orgFlag(),
			&cli.StringFlag{Name: "ds", Required: true, Usage: "datasource uid"},
		),
		Action: func(ctx context.Context, cmd *cli.Command) error {
			c, err := newClient(ctx, cmd)
			if err != nil {
				return err
			}
			expr := cmd.Args().First()
			if expr == "" {
				return fmt.Errorf("usage: glv query --org N --ds UID '<expr>'")
			}
			from, to, err := timeRange(cmd)
			if err != nil {
				return err
			}
			q := map[string]any{
				"refId":         "A",
				"expr":          expr,
				"queryType":     "range",
				"datasource":    map[string]any{"uid": cmd.String("ds")},
				"maxLines":      cmd.Int("limit"),
				"intervalMs":    60000,
				"maxDataPoints": 1000,
			}
			entries, err := runQueries(ctx, c, int64(cmd.Int("org")), []map[string]any{q}, from, to)
			if err != nil {
				return err
			}
			printEntries(entries, cmd.Bool("timestamps"), cmd.Bool("labels"))
			return nil
		},
	}
}

// lookupDashboard resolves the positional dashboard argument to a search hit
// and fetches its full JSON.
func lookupDashboard(ctx context.Context, c *client, cmd *cli.Command, overrides map[string]string) (dashHit, *dashboard, error) {
	needle := cmd.Args().First()
	if needle == "" {
		return dashHit{}, nil, fmt.Errorf("usage: glv %s <dashboard title or uid>", cmd.Name)
	}
	hit, err := findDashboard(ctx, c, int64(cmd.Int("org")), needle)
	if err != nil {
		return dashHit{}, nil, err
	}
	d, err := getDashboard(ctx, c, hit.orgID, hit.UID)
	if err != nil {
		return dashHit{}, nil, err
	}
	return hit, d, nil
}

func targetDS(t map[string]any, p panel) any {
	if ds, ok := t["datasource"]; ok && ds != nil {
		return ds
	}
	if len(p.Datasource) == 0 {
		return nil
	}
	var v any
	_ = json.Unmarshal(p.Datasource, &v)
	return v
}
