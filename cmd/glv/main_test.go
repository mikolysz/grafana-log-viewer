package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// dataStartMs is the timestamp of the fake server's oldest log line;
// /api/ds/query requests whose range ends before it return no frames, which
// lets tests exercise the empty-range paths.
const dataStartMs = 1700000000000

type dsQuery struct {
	Expr     string
	MaxLines int64
	From, To int64 // ms
}

// fakeState records every /api/ds/query the server received; the flags make
// the fake serve extra dashboards for specific scenarios.
type fakeState struct {
	dsQueries []dsQuery
	bulkOrg1  bool // org 1 lists 1001 dashboards, served in pages of 1000
	dupUID    bool // both orgs list a dashboard with the same UID "dup"
}

// fakeGrafana serves the subset of the Grafana HTTP API glv uses, with the
// response shapes a real Grafana 13 instance returns. Requests without the
// session cookie value "good" get a 401, like Grafana does for any
// missing/invalid session. Data: two orgs; org 2 has an "API Logs"
// dashboard (Loki datasource, one logs panel with an $app template
// variable) and a "Worker Logs" dashboard.
func fakeGrafana(t *testing.T) (*httptest.Server, *fakeState) {
	t.Helper()
	state := &fakeState{}
	mux := http.NewServeMux()
	auth := func(h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if cookie, err := r.Cookie("grafana_session"); err != nil || cookie.Value != "good" {
				w.WriteHeader(http.StatusUnauthorized)
				fmt.Fprint(w, `{"message":"Unauthorized"}`)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/api/user/orgs", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `[{"orgId":1,"name":"Main Org."},{"orgId":2,"name":"Team Logs"}]`)
	}))
	mux.HandleFunc("/api/search", auth(func(w http.ResponseWriter, r *http.Request) {
		org := r.Header.Get("X-Grafana-Org-Id")
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		type hit struct {
			UID         string `json:"uid"`
			Title       string `json:"title"`
			FolderTitle string `json:"folderTitle"`
		}
		var hits []hit
		if org == "2" && page == 1 {
			hits = append(hits,
				hit{"logs-api", "API Logs", "Services"},
				hit{"logs-worker", "Worker Logs", ""})
			if state.dupUID {
				hits = append(hits, hit{"dup", "Mirror Two", ""})
			}
		}
		if org == "1" {
			if state.dupUID && page == 1 {
				hits = append(hits, hit{"dup", "Mirror One", ""})
			}
			if state.bulkOrg1 {
				for i := (page - 1) * 1000; i < page*1000 && i < 1001; i++ {
					hits = append(hits, hit{fmt.Sprintf("bulk-%04d", i), fmt.Sprintf("Bulk %04d", i), ""})
				}
			}
		}
		if err := json.NewEncoder(w).Encode(hits); err != nil {
			t.Errorf("search response: %v", err)
		}
	}))
	mux.HandleFunc("/api/dashboards/uid/logs-api", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"dashboard":{
			"title":"API Logs",
			"templating":{"list":[{"name":"app","current":{"value":"api"}}]},
			"panels":[
				{"type":"row","title":"Everything","panels":[
					{"type":"logs","title":"App logs",
					 "datasource":{"type":"loki","uid":"loki-main"},
					 "targets":[{"expr":"{app=\"$app\"}"},{"expr":"{app=\"hidden\"}","hide":true}]}
				]},
				{"type":"timeseries","title":"Request rate",
				 "datasource":{"type":"prometheus","uid":"prom-main"},
				 "targets":[{"expr":"rate(requests[5m])"}]}
			]}}`)
	}))
	mux.HandleFunc("/api/dashboards/uid/logs-worker", auth(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"dashboard":{
			"title":"Worker Logs",
			"panels":[
				{"type":"logs","title":"Worker A",
				 "datasource":{"type":"loki","uid":"loki-main"},
				 "targets":[{"expr":"{job=\"worker-a\"}"}]},
				{"type":"logs","title":"Worker B",
				 "datasource":{"type":"loki","uid":"loki-main"},
				 "targets":[{"expr":"{job=\"worker-b\"}"}]}
			]}}`)
	}))
	mux.HandleFunc("/api/ds/query", auth(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Queries []map[string]any `json:"queries"`
			From    string           `json:"from"`
			To      string           `json:"to"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("ds/query body: %v", err)
		}
		from, _ := strconv.ParseInt(body.From, 10, 64)
		to, _ := strconv.ParseInt(body.To, 10, 64)
		for _, q := range body.Queries {
			lines, _ := q["maxLines"].(float64)
			state.dsQueries = append(state.dsQueries, dsQuery{
				Expr: q["expr"].(string), MaxLines: int64(lines), From: from, To: to,
			})
		}
		if to < dataStartMs {
			fmt.Fprint(w, `{"results":{"A":{"frames":[]}}}`)
			return
		}
		// A Loki logs dataframe: labels/Time/Line/tsNs/id columns, lines
		// stored with their trailing newline.
		fmt.Fprint(w, `{"results":{"A":{"frames":[{
			"schema":{"fields":[
				{"name":"labels","type":"other"},
				{"name":"Time","type":"time"},
				{"name":"Line","type":"string"},
				{"name":"tsNs","type":"string"},
				{"name":"id","type":"string"}
			]},
			"data":{"values":[
				[{"app":"api","level":"info"},{"app":"api","level":"error"}],
				[1700000000000,1700000001000],
				["request handled\n","request failed\n"],
				["1700000000000000000","1700000001000000000"],
				["id1","id2"]
			]}
		}]}}}`)
	}))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, state
}

// fakeSrv is fakeGrafana for tests that don't inspect recorded requests.
func fakeSrv(t *testing.T) *httptest.Server {
	srv, _ := fakeGrafana(t)
	return srv
}

// runGLV runs the CLI in-process against the fake server and returns stdout
// and stderr.
func runGLV(t *testing.T, srv *httptest.Server, args ...string) (string, string, error) {
	t.Helper()
	t.Setenv("GRAFANA_URL", srv.URL)
	t.Setenv("GRAFANA_SESSION", "good")
	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = outW, errW
	runErr := rootCmd().Run(context.Background(), append([]string{"glv"}, args...))
	outW.Close()
	errW.Close()
	os.Stdout, os.Stderr = oldOut, oldErr
	stdout, err := io.ReadAll(outR)
	if err != nil {
		t.Fatal(err)
	}
	stderr, err := io.ReadAll(errR)
	if err != nil {
		t.Fatal(err)
	}
	return string(stdout), string(stderr), runErr
}

func TestOrgs(t *testing.T) {
	out, _, err := runGLV(t, fakeSrv(t), "orgs")
	if err != nil {
		t.Fatal(err)
	}
	want := "1\tMain Org.\n2\tTeam Logs\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestLs(t *testing.T) {
	out, _, err := runGLV(t, fakeSrv(t), "ls")
	if err != nil {
		t.Fatal(err)
	}
	want := "2\tlogs-api\tServices/API Logs\n2\tlogs-worker\tWorker Logs\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestLogs(t *testing.T) {
	srv, _ := fakeGrafana(t)
	tests := []struct {
		name string
		args []string
		want string
	}{
		{"bare lines", []string{"logs", "api logs"}, "request handled\nrequest failed\n"},
		{"by uid", []string{"logs", "logs-api"}, "request handled\nrequest failed\n"},
		{"timestamps", []string{"logs", "-t", "api logs"},
			"2023-11-14T22:13:20.000Z request handled\n2023-11-14T22:13:21.000Z request failed\n"},
		{"labels", []string{"logs", "-l", "api logs"},
			"[app=api,level=info] request handled\n[app=api,level=error] request failed\n"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			out, _, err := runGLV(t, srv, tt.args...)
			if err != nil {
				t.Fatal(err)
			}
			if out != tt.want {
				t.Errorf("got %q, want %q", out, tt.want)
			}
		})
	}
}

func TestLogsErrors(t *testing.T) {
	srv, _ := fakeGrafana(t)
	tests := []struct {
		name    string
		args    []string
		wantErr string
	}{
		{"no match", []string{"logs", "nonexistent"}, "no dashboard matches"},
		{"ambiguous", []string{"logs", "logs"}, "matches 2 dashboards"},
		{"no logs panels", []string{"logs", "--panel", "nope", "api logs"}, "no logs panels matched"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, _, err := runGLV(t, srv, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("got error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestPanels(t *testing.T) {
	out, _, err := runGLV(t, fakeSrv(t), "panels", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	want := "App logs\tloki-main\t{app=\"api\"}\nApp logs\tloki-main\t{app=\"hidden\"}\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestVarOverride(t *testing.T) {
	out, _, err := runGLV(t, fakeSrv(t), "panels", "--var", "app=worker", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `{app="worker"}`) {
		t.Errorf("override not applied: %q", out)
	}
}

func TestQuery(t *testing.T) {
	out, _, err := runGLV(t, fakeSrv(t), "query", "--org", "2", "--ds", "loki-main", `{app="api"}`)
	if err != nil {
		t.Fatal(err)
	}
	if out != "request handled\nrequest failed\n" {
		t.Errorf("got %q", out)
	}
}

// TestRetryOn401 exercises the auth loop: Grafana signals an invalid session
// with 401 (and only that — permission errors are 403), and do() retries the
// same request with the next cookie candidate.
func TestRetryOn401(t *testing.T) {
	srv, _ := fakeGrafana(t)
	candidates := []string{"stale1", "stale2", "good"}
	c := &client{base: srv.URL, hc: srv.Client(), nextSession: func() (string, error) {
		if len(candidates) == 0 {
			return "", fmt.Errorf("exhausted")
		}
		s := candidates[0]
		candidates = candidates[1:]
		return s, nil
	}}
	orgs, err := listOrgs(context.Background(), c)
	if err != nil {
		t.Fatal(err)
	}
	if len(orgs) != 2 || c.session != "good" {
		t.Errorf("orgs=%v session=%q", orgs, c.session)
	}
}

func TestAllCandidatesRejected(t *testing.T) {
	srv, _ := fakeGrafana(t)
	c := &client{base: srv.URL, hc: srv.Client(), nextSession: func() (string, error) {
		return "", fmt.Errorf("out of cookies")
	}}
	if _, err := listOrgs(context.Background(), c); err == nil || err.Error() != "out of cookies" {
		t.Errorf("got %v, want the candidate source's error", err)
	}
}

func TestExplicitSessionRejected(t *testing.T) {
	srv, _ := fakeGrafana(t)
	t.Setenv("GRAFANA_URL", srv.URL)
	t.Setenv("GRAFANA_SESSION", "stale")
	err := rootCmd().Run(context.Background(), []string{"glv", "orgs"})
	if err == nil || !strings.Contains(err.Error(), "GRAFANA_SESSION is expired or invalid") {
		t.Errorf("got %v", err)
	}
}

func TestSetURLAndConfig(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GRAFANA_URL", "")
	t.Setenv("GRAFANA_SESSION", "good")

	err := rootCmd().Run(context.Background(), []string{"glv", "orgs"})
	if err == nil || !strings.Contains(err.Error(), "no Grafana URL configured") {
		t.Fatalf("first run without config: got %v", err)
	}

	err = rootCmd().Run(context.Background(), []string{"glv", "set-url", "not-a-url"})
	if err == nil || !strings.Contains(err.Error(), "not an absolute URL") {
		t.Fatalf("bad url: got %v", err)
	}

	srv, _ := fakeGrafana(t)
	if err := rootCmd().Run(context.Background(), []string{"glv", "set-url", srv.URL + "/"}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "glv", "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg glvConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.URL != srv.URL {
		t.Errorf("config URL = %q, want %q (trailing slash stripped)", cfg.URL, srv.URL)
	}

	// The URL now comes from the config file alone.
	if err := rootCmd().Run(context.Background(), []string{"glv", "orgs"}); err != nil {
		t.Errorf("orgs via config-file URL: %v", err)
	}
}

func TestParseWhen(t *testing.T) {
	now := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		in      string
		want    time.Time
		wantErr bool
	}{
		{in: "now", want: now},
		{in: "30m", want: now.Add(-30 * time.Minute)},
		{in: "2h", want: now.Add(-2 * time.Hour)},
		{in: "3d", want: now.Add(-72 * time.Hour)},
		{in: "2024-04-30T10:00:00Z", want: time.Date(2024, 4, 30, 10, 0, 0, 0, time.UTC)},
		{in: "yesterday", wantErr: true},
		{in: "d", wantErr: true},
	}
	for _, tt := range tests {
		got, err := parseWhen(tt.in, now)
		if (err != nil) != tt.wantErr {
			t.Errorf("parseWhen(%q) error = %v", tt.in, err)
			continue
		}
		if !tt.wantErr && !got.Equal(tt.want) {
			t.Errorf("parseWhen(%q) = %v, want %v", tt.in, got, tt.want)
		}
	}
}

func TestInterp(t *testing.T) {
	vars := map[string]varValue{
		"app":  {values: []string{"api"}},
		"env":  {values: []string{"prod"}},
		"apps": {values: []string{"web.1", "web.2"}, escape: true},
	}
	tests := []struct{ in, want string }{
		{`{app="$app"}`, `{app="api"}`},
		{`{app="${app}"}`, `{app="api"}`},
		{`{app="${app:regex}"}`, `{app="api"}`},
		{`{app="[[app]]"}`, `{app="api"}`},
		{`{app="$app",env="$env"}`, `{app="api",env="prod"}`},
		// Multi-value: the Loki default escapes with doubled backslashes
		// (the value sits inside a quoted LogQL string).
		{`{app=~"$apps"}`, `{app=~"web\\.1|web\\.2"}`},
		{`{app=~"${apps:regex}"}`, `{app=~"(web\.1|web\.2)"}`},
		{`{app=~"${apps:pipe}"}`, `{app=~"web.1|web.2"}`},
		{`{app=~"${apps:csv}"}`, `{app=~"web.1,web.2"}`},
		{`rate({app="$app"}[$__interval])`, `rate({app="api"}[$__interval])`}, // unknown vars stay
		{`no refs`, `no refs`},
	}
	for _, tt := range tests {
		got, err := interp(tt.in, vars)
		if err != nil {
			t.Errorf("interp(%q): %v", tt.in, err)
			continue
		}
		if got != tt.want {
			t.Errorf("interp(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}

	if _, err := interp(`{app="${apps:glob}"}`, vars); err == nil ||
		!strings.Contains(err.Error(), "unsupported variable format") {
		t.Errorf("glob format: got %v, want unsupported-format error", err)
	}
}

func TestFormatVar(t *testing.T) {
	tests := []struct {
		name   string
		v      varValue
		format string
		want   string
	}{
		{"single as-is", varValue{values: []string{"api"}}, "", "api"},
		{"all sentinel", varValue{values: []string{"$__all"}, escape: true}, "", ".+"},
		{"multi escaped", varValue{values: []string{"a.b", `c\d`}, escape: true}, "", `a\\.b|c\\\\d`},
		{"include-all single escaped", varValue{values: []string{"web.1"}, escape: true}, "", `web\\.1`},
		{"regex single", varValue{values: []string{"web.1"}}, "regex", `web\.1`},
		{"regex multi", varValue{values: []string{"a", "b"}}, "regex", "(a|b)"},
		{"pipe", varValue{values: []string{"a.b", "c"}}, "pipe", "a.b|c"},
		{"raw", varValue{values: []string{"a", "b"}}, "raw", "a,b"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := formatVar(tt.v, tt.format)
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Errorf("formatVar(%v, %q) = %q, want %q", tt.v, tt.format, got, tt.want)
			}
		})
	}
}

func TestVarValues(t *testing.T) {
	tests := []struct {
		in   any
		want string
	}{
		{"api", "api"},
		{[]any{"api", "worker"}, "api worker"},
		{float64(3), "3"},
	}
	for _, tt := range tests {
		if got := strings.Join(varValues(tt.in), " "); got != tt.want {
			t.Errorf("varValues(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestResolveDS(t *testing.T) {
	vars := map[string]varValue{"ds": {values: []string{"loki-main"}}}
	tests := []struct {
		name    string
		in      any
		wantUID string
		wantErr bool
	}{
		{name: "variable string", in: "$ds", wantUID: "loki-main"},
		{name: "map", in: map[string]any{"type": "loki", "uid": "loki-main"}, wantUID: "loki-main"},
		{name: "map with variable uid", in: map[string]any{"uid": "${ds}"}, wantUID: "loki-main"},
		{name: "unknown variable", in: "$other", wantErr: true},
		{name: "unknown variable in map", in: map[string]any{"uid": "$other"}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ds, err := resolveDS(tt.in, vars)
			if (err != nil) != tt.wantErr {
				t.Fatalf("error = %v", err)
			}
			if !tt.wantErr && ds["uid"] != tt.wantUID {
				t.Errorf("uid = %v, want %q", ds["uid"], tt.wantUID)
			}
		})
	}
}

// TestGrep checks that --grep becomes a server-side LogQL line filter rather
// than local post-filtering.
func TestGrep(t *testing.T) {
	srv, state := fakeGrafana(t)
	_, _, err := runGLV(t, srv, "logs", "-g", "failed", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	want := `{app="api"} |~ "failed"`
	if got := state.dsQueries[0].Expr; got != want {
		t.Errorf("server saw expr %q, want %q", got, want)
	}
}

// TestUntilLatest checks that --until latest anchors the range to the newest
// ingested line (found by a maxLines=1 probe) instead of the wall clock.
func TestUntilLatest(t *testing.T) {
	srv, state := fakeGrafana(t)
	_, _, err := runGLV(t, srv, "logs", "--until", "latest", "--since", "30m", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	if len(state.dsQueries) != 2 {
		t.Fatalf("got %d ds queries, want probe + real", len(state.dsQueries))
	}
	probe, real := state.dsQueries[0], state.dsQueries[1]
	if probe.MaxLines != 1 {
		t.Errorf("probe maxLines = %d, want 1", probe.MaxLines)
	}
	wantTo := int64(1700000001000 + 1) // newest line + 1ms
	if real.To != wantTo || real.From != wantTo-30*60*1000 {
		t.Errorf("real query range %d..%d, want %d..%d", real.From, real.To, wantTo-30*60*1000, wantTo)
	}
}

// TestEmptyRangeHint checks the stderr hint when the requested range has no
// lines but older ones exist (the skewed-clock trap).
func TestEmptyRangeHint(t *testing.T) {
	srv, _ := fakeGrafana(t)
	out, stderr, err := runGLV(t, srv,
		"logs", "--since", "2001-01-01T00:00:00Z", "--until", "2001-01-02T00:00:00Z", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	if out != "" {
		t.Errorf("stdout = %q, want empty", out)
	}
	want := "newest matching line is at 2023-11-14T22:13:21Z (try --until latest)"
	if !strings.Contains(stderr, want) {
		t.Errorf("stderr %q missing %q", stderr, want)
	}
}

// TestMultiPanelStdout checks the stdout contract with several panels: bare
// log lines only, with panel attribution on stderr.
func TestMultiPanelStdout(t *testing.T) {
	srv, _ := fakeGrafana(t)
	out, stderr, err := runGLV(t, srv, "logs", "worker logs")
	if err != nil {
		t.Fatal(err)
	}
	want := strings.Repeat("request handled\nrequest failed\n", 2)
	if out != want {
		t.Errorf("stdout = %q, want %q", out, want)
	}
	for _, panel := range []string{`panel "Worker A": 2 lines`, `panel "Worker B": 2 lines`} {
		if !strings.Contains(stderr, panel) {
			t.Errorf("stderr %q missing %q", stderr, panel)
		}
	}
}

// TestUIDAmbiguousAcrossOrgs: Grafana scopes dashboard-UID uniqueness to an
// org, so a UID match across all orgs can be ambiguous and must error rather
// than silently pick the first org.
func TestUIDAmbiguousAcrossOrgs(t *testing.T) {
	srv, state := fakeGrafana(t)
	state.dupUID = true
	_, _, err := runGLV(t, srv, "logs", "dup")
	if err == nil || !strings.Contains(err.Error(), "matches 2 dashboards") {
		t.Errorf("got %v, want ambiguity error", err)
	}
}

// TestSearchPagination checks that dashboard listing fetches /api/search
// pages until a short one, instead of stopping at the first 1000 hits.
func TestSearchPagination(t *testing.T) {
	srv, state := fakeGrafana(t)
	state.bulkOrg1 = true
	out, _, err := runGLV(t, srv, "ls", "--org", "1")
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	if len(lines) != 1001 {
		t.Fatalf("got %d dashboards, want 1001", len(lines))
	}
	if want := "1\tbulk-1000\tBulk 1000"; lines[1000] != want {
		t.Errorf("last line %q, want %q", lines[1000], want)
	}
}

// TestFrameEntriesNanoPrecision checks that the nanosecond tsNs field breaks
// ties the millisecond time field can't: two lines in the same millisecond
// keep their true order.
func TestFrameEntriesNanoPrecision(t *testing.T) {
	var f frame
	err := json.Unmarshal([]byte(`{
		"schema":{"fields":[
			{"name":"Time","type":"time"},
			{"name":"Line","type":"string"},
			{"name":"tsNs","type":"string"}
		]},
		"data":{"values":[
			[1700000000000,1700000000000],
			["second\n","first\n"],
			["1700000000000000002","1700000000000000001"]
		]}
	}`), &f)
	if err != nil {
		t.Fatal(err)
	}
	entries := frameEntries(f)
	if len(entries) != 2 {
		t.Fatalf("got %d entries", len(entries))
	}
	if !entries[0].ts.After(entries[1].ts) {
		t.Errorf("tsNs not used: %v vs %v", entries[0].ts, entries[1].ts)
	}
	if entries[0].ts.UnixNano() != 1700000000000000002 {
		t.Errorf("ts = %d ns, want full tsNs precision", entries[0].ts.UnixNano())
	}
}

// TestFrameEntriesMetricFrame checks that frames without a time+string column
// pair (e.g. a metric frame riding along in the response) yield nothing.
func TestFrameEntriesMetricFrame(t *testing.T) {
	var f frame
	err := json.Unmarshal([]byte(`{
		"schema":{"fields":[{"name":"Time","type":"time"},{"name":"Value","type":"number"}]},
		"data":{"values":[[1700000000000],[42]]}
	}`), &f)
	if err != nil {
		t.Fatal(err)
	}
	if got := frameEntries(f); got != nil {
		t.Errorf("got %v entries from a metric frame, want none", got)
	}
}
