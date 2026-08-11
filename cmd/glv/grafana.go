package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------- API types ----------

type userOrg struct {
	OrgID int64  `json:"orgId"`
	Name  string `json:"name"`
}

type dashHit struct {
	UID         string `json:"uid"`
	Title       string `json:"title"`
	FolderTitle string `json:"folderTitle"`
	orgID       int64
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
	Name       string `json:"name"`
	Multi      bool   `json:"multi"`
	IncludeAll bool   `json:"includeAll"`
	Current    struct {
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
		// /api/search caps each response at its limit parameter, so pages
		// are fetched until a short one marks the end.
		for page := 1; ; page++ {
			var hits []dashHit
			path := fmt.Sprintf("/api/search?type=dash-db&limit=1000&page=%d", page)
			if err := c.do(ctx, "GET", o.OrgID, path, nil, &hits); err != nil {
				return nil, fmt.Errorf("org %d: %w", o.OrgID, err)
			}
			for i := range hits {
				hits[i].orgID = o.OrgID
			}
			all = append(all, hits...)
			if len(hits) < 1000 {
				break
			}
		}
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
	// Grafana scopes UID uniqueness to an org, so even a UID match can be
	// ambiguous when the same UID exists in several orgs.
	var uid, exact, substr []dashHit
	for _, h := range hits {
		title := strings.ToLower(h.Title)
		switch {
		case h.UID == needle:
			uid = append(uid, h)
		case title == lower:
			exact = append(exact, h)
		case strings.Contains(title, lower):
			substr = append(substr, h)
		}
	}
	matches := uid
	if len(matches) == 0 {
		matches = exact
	}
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

var varRefRe = regexp.MustCompile(`\$\{(\w+)(?::([^}]*))?\}|\$(\w+)|\[\[(\w+)\]\]`)

// varValue is a template variable's state as substitution needs it: the
// selected value(s) plus whether Grafana's Loki datasource would regex-escape
// them (it does for multi and include-all variables).
type varValue struct {
	values []string
	escape bool
}

// dashVars builds the substitution map from the dashboard's saved variable
// values, with CLI --var overrides applied on top. Override text is
// substituted verbatim — never escaped — so the CLI can inject literal
// regexes on purpose.
func dashVars(d *dashboard, overrides map[string]string) map[string]varValue {
	vars := map[string]varValue{}
	for _, v := range d.Templating.List {
		vars[v.Name] = varValue{values: varValues(v.Current.Value), escape: v.Multi || v.IncludeAll}
	}
	for k, v := range overrides {
		vars[k] = varValue{values: []string{v}}
	}
	return vars
}

func varValues(v any) []string {
	switch val := v.(type) {
	case string:
		return []string{val}
	case []any:
		out := make([]string, len(val))
		for i, item := range val {
			out[i] = fmt.Sprint(item)
		}
		return out
	default:
		return []string{fmt.Sprint(v)}
	}
}

// lokiSpecialRegexEscape mirrors the escaping Grafana's Loki datasource
// applies to multi-value variables (lokiSpecialRegexEscape in
// grafana/grafana-loki-datasource): backslashes and regex metacharacters get
// a doubled backslash, because the substituted value lands inside a quoted
// LogQL string where `\\` parses back to a single `\`.
var lokiSpecialChars = regexp.MustCompile(`[$^*{}\[\]+?.()|]`)

func lokiSpecialRegexEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\\\`)
	return lokiSpecialChars.ReplaceAllString(s, `\\$0`)
}

// formatVar renders a variable's values for substitution. format is the
// ${var:format} suffix; with none, Grafana delegates formatting to the
// datasource and the Loki rule applies: multi/include-all values are
// regex-escaped and joined with "|", anything else is substituted as-is.
// The explicit formats follow Grafana's format registry; ones glv doesn't
// implement are an error rather than a silently mangled query.
func formatVar(v varValue, format string) (string, error) {
	for _, val := range v.values {
		if val == "$__all" {
			// glv can't expand All to the option list the way Grafana's
			// frontend does; a match-everything regex is what dashboards
			// use it for.
			return ".+", nil
		}
	}
	switch format {
	case "":
		if !v.escape {
			return strings.Join(v.values, "|"), nil
		}
		esc := make([]string, len(v.values))
		for i, val := range v.values {
			esc[i] = lokiSpecialRegexEscape(val)
		}
		return strings.Join(esc, "|"), nil
	case "regex":
		esc := make([]string, len(v.values))
		for i, val := range v.values {
			esc[i] = regexp.QuoteMeta(val)
		}
		if len(esc) == 1 {
			return esc[0], nil
		}
		return "(" + strings.Join(esc, "|") + ")", nil
	case "pipe":
		return strings.Join(v.values, "|"), nil
	case "raw", "csv":
		return strings.Join(v.values, ","), nil
	default:
		return "", fmt.Errorf("unsupported variable format %q (glv supports regex, pipe, raw, csv)", format)
	}
}

// interp replaces $var, ${var}, ${var:format} and [[var]] references that
// have a known value; unknown references (e.g. $__interval, which Grafana's
// datasource backend interpolates from intervalMs) are left untouched.
func interp(s string, vars map[string]varValue) (string, error) {
	var firstErr error
	out := varRefRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := varRefRe.FindStringSubmatch(m)
		name := sub[1] + sub[3] + sub[4] // exactly one name group is non-empty
		v, ok := vars[name]
		if !ok {
			return m
		}
		formatted, err := formatVar(v, sub[2])
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			return m
		}
		return formatted
	})
	return out, firstErr
}

// ---------- querying ----------

type entry struct {
	ts     time.Time
	line   string
	labels string
}

// targetDS picks the datasource reference for a target: the target's own,
// falling back to the panel's.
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

// resolveDS turns a panel/target datasource reference into the {uid, type}
// object /api/ds/query expects, resolving datasource template variables.
func resolveDS(raw any, vars map[string]varValue) (map[string]any, error) {
	switch v := raw.(type) {
	case nil:
		return nil, nil
	case string:
		if strings.HasPrefix(v, "$") {
			if vv, ok := vars[strings.Trim(v, "${}")]; ok {
				uid, err := formatVar(vv, "")
				if err != nil {
					return nil, err
				}
				return map[string]any{"uid": uid}, nil
			}
		}
		return nil, fmt.Errorf("unresolvable datasource reference %q", v)
	case map[string]any:
		ds := maps.Clone(v)
		if uid, ok := ds["uid"].(string); ok && strings.HasPrefix(uid, "$") {
			name := strings.Trim(uid, "${}")
			vv, ok := vars[name]
			if !ok {
				return nil, fmt.Errorf("datasource variable $%s has no value", name)
			}
			resolved, err := formatVar(vv, "")
			if err != nil {
				return nil, err
			}
			ds["uid"] = resolved
		}
		return ds, nil
	default:
		return nil, fmt.Errorf("unrecognized datasource reference: %v", raw)
	}
}

// panelQueries builds the /api/ds/query payload entries for all visible
// targets of a logs panel. grep, when non-empty, is appended to each
// expression as a server-side LogQL regex line filter (`|~`), so filtering
// happens in Loki instead of on pulled-down lines.
func panelQueries(p panel, vars map[string]varValue, limit int64, grep string) ([]map[string]any, error) {
	var queries []map[string]any
	for _, t := range p.Targets {
		if hide, _ := t["hide"].(bool); hide {
			continue
		}
		ds, err := resolveDS(targetDS(t, p), vars)
		if err != nil {
			return nil, fmt.Errorf("panel %q: %w", p.Title, err)
		}
		if ds == nil {
			return nil, fmt.Errorf("panel %q: no datasource on panel or target", p.Title)
		}
		q := maps.Clone(t)
		if expr, ok := q["expr"].(string); ok {
			e, err := interp(expr, vars)
			if err != nil {
				return nil, fmt.Errorf("panel %q: %w", p.Title, err)
			}
			if grep != "" {
				e += " |~ " + strconv.Quote(grep)
			}
			q["expr"] = e
		}
		q["refId"] = string(rune('A' + len(queries)))
		q["datasource"] = ds
		q["maxLines"] = limit
		q["intervalMs"] = 60000
		q["maxDataPoints"] = 1000
		queries = append(queries, q)
	}
	return queries, nil
}

// newestIn returns the timestamp of the newest line the queries can reach in
// the 30 days ending at ref (zero time if there is none). Loki serves
// queries newest-first, so maxLines=1 is enough.
func newestIn(ctx context.Context, c *client, orgID int64, queries []map[string]any, ref time.Time) (time.Time, error) {
	probe := make([]map[string]any, len(queries))
	for i, q := range queries {
		p := maps.Clone(q)
		p["maxLines"] = int64(1)
		p["refId"] = string(rune('A' + i))
		probe[i] = p
	}
	entries, err := runQueries(ctx, c, orgID, probe, ref.Add(-30*24*time.Hour), ref)
	if err != nil || len(entries) == 0 {
		return time.Time{}, err
	}
	return entries[len(entries)-1].ts, nil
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
// (e.g. metric frames) yield nothing. Loki stores log lines with their
// trailing newline; it is stripped so printing doesn't double-space.
func frameEntries(f frame) []entry {
	timeIdx, lineIdx, labelsIdx, tsNsIdx := -1, -1, -1, -1
	for i, fl := range f.Schema.Fields {
		switch {
		case fl.Type == "time" && timeIdx < 0:
			timeIdx = i
		case fl.Name == "labels" && labelsIdx < 0:
			labelsIdx = i
		case fl.Name == "tsNs" && fl.Type == "string":
			tsNsIdx = i
		case fl.Type == "string" && (lineIdx < 0 || fl.Name == "Line"):
			lineIdx = i
		}
	}
	if timeIdx < 0 || lineIdx < 0 {
		return nil
	}
	times, lines := f.Data.Values[timeIdx], f.Data.Values[lineIdx]
	out := make([]entry, len(times))
	for r := range times {
		// The time field is millisecond-truncated; Loki ships the full
		// nanosecond timestamp in the string "tsNs" field, and without it
		// lines within the same millisecond would sort nondeterministically.
		ts := time.UnixMilli(int64(times[r].(float64))).UTC()
		if tsNsIdx >= 0 {
			ns, err := strconv.ParseInt(f.Data.Values[tsNsIdx][r].(string), 10, 64)
			if err == nil {
				ts = time.Unix(0, ns).UTC()
			}
		}
		out[r] = entry{
			ts:   ts,
			line: strings.TrimRight(lines[r].(string), "\n"),
		}
		if labelsIdx >= 0 {
			out[r].labels = compactLabels(f.Data.Values[labelsIdx][r].(map[string]any))
		}
	}
	return out
}

func compactLabels(m map[string]any) string {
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
