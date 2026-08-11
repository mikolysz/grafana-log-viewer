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
	"strings"
	"testing"
	"time"
)

// fakeGrafana serves the subset of the Grafana HTTP API glv uses, with the
// response shapes a real Grafana 13 instance returns. Requests without the
// session cookie value "good" get a 401, like Grafana does for any
// missing/invalid session. Data: two orgs; org 2 has an "API Logs"
// dashboard (Loki datasource, one logs panel with an $app template
// variable) and a "Worker Logs" dashboard.
func fakeGrafana(t *testing.T) *httptest.Server {
	t.Helper()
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
		if r.Header.Get("X-Grafana-Org-Id") != "2" {
			fmt.Fprint(w, `[]`)
			return
		}
		fmt.Fprint(w, `[
			{"uid":"logs-api","title":"API Logs","folderTitle":"Services"},
			{"uid":"logs-worker","title":"Worker Logs","folderTitle":""}
		]`)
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
	mux.HandleFunc("/api/ds/query", auth(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Queries []map[string]any `json:"queries"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("ds/query body: %v", err)
		}
		if expr := body.Queries[0]["expr"]; expr != `{app="api"}` {
			t.Errorf("ds/query got expr %q, want interpolated {app=\"api\"}", expr)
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
	return srv
}

// runGLV runs the CLI in-process against the fake server and returns stdout.
func runGLV(t *testing.T, srv *httptest.Server, args ...string) (string, error) {
	t.Helper()
	t.Setenv("GRAFANA_URL", srv.URL)
	t.Setenv("GRAFANA_SESSION", "good")
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := rootCmd().Run(context.Background(), append([]string{"glv"}, args...))
	w.Close()
	os.Stdout = old
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return string(out), runErr
}

func TestOrgs(t *testing.T) {
	out, err := runGLV(t, fakeGrafana(t), "orgs")
	if err != nil {
		t.Fatal(err)
	}
	want := "1\tMain Org.\n2\tTeam Logs\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestLs(t *testing.T) {
	out, err := runGLV(t, fakeGrafana(t), "ls")
	if err != nil {
		t.Fatal(err)
	}
	want := "2\tlogs-api\tServices/API Logs\n2\tlogs-worker\tWorker Logs\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestLogs(t *testing.T) {
	srv := fakeGrafana(t)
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
			out, err := runGLV(t, srv, tt.args...)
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
	srv := fakeGrafana(t)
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
			_, err := runGLV(t, srv, tt.args...)
			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("got error %v, want one containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestPanels(t *testing.T) {
	out, err := runGLV(t, fakeGrafana(t), "panels", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	want := "App logs\tloki-main\t{app=\"api\"}\nApp logs\tloki-main\t{app=\"hidden\"}\n"
	if out != want {
		t.Errorf("got %q, want %q", out, want)
	}
}

func TestVarOverride(t *testing.T) {
	out, err := runGLV(t, fakeGrafana(t), "panels", "--var", "app=worker", "api logs")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, `{app="worker"}`) {
		t.Errorf("override not applied: %q", out)
	}
}

func TestQuery(t *testing.T) {
	out, err := runGLV(t, fakeGrafana(t), "query", "--org", "2", "--ds", "loki-main", `{app="api"}`)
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
	srv := fakeGrafana(t)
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
	srv := fakeGrafana(t)
	c := &client{base: srv.URL, hc: srv.Client(), nextSession: func() (string, error) {
		return "", fmt.Errorf("out of cookies")
	}}
	if _, err := listOrgs(context.Background(), c); err == nil || err.Error() != "out of cookies" {
		t.Errorf("got %v, want the candidate source's error", err)
	}
}

func TestExplicitSessionRejected(t *testing.T) {
	srv := fakeGrafana(t)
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

	srv := fakeGrafana(t)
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
	vars := map[string]string{"app": "api", "env": "prod"}
	tests := []struct{ in, want string }{
		{`{app="$app"}`, `{app="api"}`},
		{`{app="${app}"}`, `{app="api"}`},
		{`{app="${app:regex}"}`, `{app="api"}`},
		{`{app="[[app]]"}`, `{app="api"}`},
		{`{app="$app",env="$env"}`, `{app="api",env="prod"}`},
		{`rate({app="$app"}[$__interval])`, `rate({app="api"}[$__interval])`}, // unknown vars stay
		{`no refs`, `no refs`},
	}
	for _, tt := range tests {
		if got := interp(tt.in, vars); got != tt.want {
			t.Errorf("interp(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestFormatVarValue(t *testing.T) {
	tests := []struct {
		in   any
		want string
	}{
		{"api", "api"},
		{"$__all", ".+"},
		{[]any{"api", "worker"}, "api|worker"},
		{[]any{"$__all"}, ".+"},
	}
	for _, tt := range tests {
		if got := formatVarValue(tt.in); got != tt.want {
			t.Errorf("formatVarValue(%v) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestResolveDS(t *testing.T) {
	vars := map[string]string{"ds": "loki-main"}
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
