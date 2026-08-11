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
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/browserutils/kooky"
	_ "github.com/browserutils/kooky/browser/all" // register cookie store finders
	"github.com/urfave/cli/v3"
)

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

func saveConfig(cfg glvConfig) (string, error) {
	path, err := configPath()
	if err != nil {
		return "", err
	}
	b, err := json.MarshalIndent(cfg, "", "  ")
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	return path, os.WriteFile(path, append(b, '\n'), 0o644)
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
			return nil, fmt.Errorf("bad Grafana URL: %w", err)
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
			// Go's TLS verification on macOS asks the Security framework to
			// evaluate the certificate chain; sandboxes that block keychain
			// access make it fail with an opaque OSStatus code.
			if strings.Contains(err.Error(), "OSStatus") {
				return fmt.Errorf("%w (macOS refused TLS certificate evaluation — sandboxes often block keychain access; run glv outside the sandbox)", err)
			}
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
	storeErrs := map[string]string{}
	tierIdx, found := 0, 0
	var queue []string
	return func() (string, error) {
		for len(queue) == 0 && tierIdx < len(tiers) {
			var cands []*kooky.Cookie
			for _, st := range tiers[tierIdx] {
				checked[st.Browser()] = true
				// kooky applies non-value filters before retrieving values,
				// so only name-matching cookies get decrypted. A failing
				// store doesn't abort the search — another browser may still
				// hold a working session — but its error is kept so an empty
				// result can say why instead of just "no cookie".
				for cookie, err := range st.TraverseCookies(kooky.Name("grafana_session"), kooky.Valid) {
					if err != nil {
						if _, seen := storeErrs[st.Browser()]; !seen {
							storeErrs[st.Browser()] = err.Error()
						}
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
			msg := fmt.Sprintf("no grafana_session cookie for %s (checked: %s); log in to Grafana in your browser first, or set GRAFANA_SESSION", host, strings.Join(browsers, ", "))
			if len(storeErrs) > 0 {
				failed := make([]string, 0, len(storeErrs))
				for b := range storeErrs {
					failed = append(failed, b)
				}
				sort.Strings(failed)
				for i, b := range failed {
					failed[i] = b + ": " + storeErrs[b]
				}
				msg += "\nsome cookie stores could not be read: " + strings.Join(failed, "; ")
			}
			return "", fmt.Errorf("%s", msg)
		}
		s := queue[0]
		queue = queue[1:]
		return s, nil
	}, nil
}
