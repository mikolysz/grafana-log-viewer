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
	"context"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/urfave/cli/v3"
)

func main() {
	if err := rootCmd().Run(context.Background(), os.Args); err != nil {
		fmt.Fprintln(os.Stderr, "glv:", err)
		os.Exit(1)
	}
}

func rootCmd() *cli.Command {
	return &cli.Command{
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
}

// ---------- flags and argument parsing ----------

func orgFlag() cli.Flag {
	return &cli.IntFlag{Name: "org", Usage: "restrict to one Grafana org id"}
}

func timeFlags() []cli.Flag {
	return []cli.Flag{
		&cli.StringFlag{Name: "since", Value: "1h", Usage: "start of range: duration (30m, 2h, 3d) or RFC3339"},
		&cli.StringFlag{Name: "until", Value: "now", Usage: "end of range: now, latest (anchor to the newest ingested line), duration, or RFC3339"},
		&cli.IntFlag{Name: "limit", Aliases: []string{"n"}, Value: 100, Usage: "max lines per query (keeps the newest N in range)"},
		&cli.StringFlag{Name: "grep", Aliases: []string{"g"}, Usage: "only lines matching this RE2 regex (filtered server-side via LogQL |~)"},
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
	if days, err := strconv.Atoi(strings.TrimSuffix(s, "d")); err == nil && strings.HasSuffix(s, "d") {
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

// runRange executes queries over the flag-given time range. `--until latest`
// anchors the range to the newest line the queries can reach instead of the
// wall clock (useful when the log source's clock is skewed or the stream has
// gone quiet). When the range comes up empty, a stderr hint reports where
// the newest matching line actually is, so an empty result is actionable
// rather than a dead end.
func runRange(ctx context.Context, c *client, cmd *cli.Command, orgID int64, queries []map[string]any) (entries []entry, from, to time.Time, err error) {
	now := time.Now()
	if cmd.String("until") == "latest" {
		newest, err := newestIn(ctx, c, orgID, queries, now)
		if err != nil {
			return nil, from, to, err
		}
		if newest.IsZero() {
			return nil, from, to, fmt.Errorf("no matching lines in the 30 days before now, nothing to anchor --until latest to")
		}
		to = newest.Add(time.Millisecond)
		if from, err = parseWhen(cmd.String("since"), to); err != nil {
			return nil, from, to, err
		}
	} else {
		if from, err = parseWhen(cmd.String("since"), now); err != nil {
			return nil, from, to, err
		}
		if to, err = parseWhen(cmd.String("until"), now); err != nil {
			return nil, from, to, err
		}
	}
	if entries, err = runQueries(ctx, c, orgID, queries, from, to); err != nil {
		return nil, from, to, err
	}
	if len(entries) == 0 && cmd.String("until") != "latest" {
		rng := from.UTC().Format(time.RFC3339) + ".." + to.UTC().Format(time.RFC3339)
		if newest, err := newestIn(ctx, c, orgID, queries, now); err == nil && !newest.IsZero() {
			fmt.Fprintf(os.Stderr, "glv: no lines in %s; newest matching line is at %s (try --until latest)\n",
				rng, newest.UTC().Format(time.RFC3339))
		} else if err == nil {
			fmt.Fprintf(os.Stderr, "glv: no lines in %s, nor in the 30 days before now\n", rng)
		}
	}
	return entries, from, to, nil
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

// lookupDashboard resolves the positional dashboard argument to a search hit
// and fetches its full JSON.
func lookupDashboard(ctx context.Context, c *client, cmd *cli.Command) (dashHit, *dashboard, error) {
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
			_, d, err := lookupDashboard(ctx, c, cmd)
			if err != nil {
				return err
			}
			vars := dashVars(d, overrides)
			for _, p := range logsPanels(d.Panels) {
				for _, t := range p.Targets {
					ds := "-"
					dsm, err := resolveDS(targetDS(t, p), vars)
					if err != nil {
						return fmt.Errorf("panel %q: %w", p.Title, err)
					}
					if dsm != nil {
						if uid, ok := dsm["uid"].(string); ok {
							ds = uid
						}
					}
					expr, _ := t["expr"].(string)
					interpolated, err := interp(expr, vars)
					if err != nil {
						return fmt.Errorf("panel %q: %w", p.Title, err)
					}
					fmt.Printf("%s\t%s\t%s\n", p.Title, ds, interpolated)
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
			hit, d, err := lookupDashboard(ctx, c, cmd)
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
			var from, to time.Time
			for _, p := range panels {
				queries, err := panelQueries(p, vars, int64(cmd.Int("limit")), cmd.String("grep"))
				if err != nil {
					return err
				}
				if len(queries) == 0 {
					continue
				}
				var entries []entry
				if entries, from, to, err = runRange(ctx, c, cmd, hit.orgID, queries); err != nil {
					return fmt.Errorf("panel %q: %w", p.Title, err)
				}
				// stdout carries nothing but log lines — panel attribution,
				// like all other metadata, goes to stderr.
				if len(panels) > 1 {
					fmt.Fprintf(os.Stderr, "glv: panel %q: %d lines\n", p.Title, len(entries))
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
			if grep := cmd.String("grep"); grep != "" {
				expr += " |~ " + strconv.Quote(grep)
			}
			q := map[string]any{
				"refId":         "A",
				"expr":          expr,
				"queryType":     "range",
				"datasource":    map[string]any{"uid": cmd.String("ds")},
				"maxLines":      int64(cmd.Int("limit")),
				"intervalMs":    60000,
				"maxDataPoints": 1000,
			}
			entries, _, _, err := runRange(ctx, c, cmd, int64(cmd.Int("org")), []map[string]any{q})
			if err != nil {
				return err
			}
			printEntries(entries, cmd.Bool("timestamps"), cmd.Bool("labels"))
			return nil
		},
	}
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
			cfg, err := loadConfig()
			if err != nil {
				return err
			}
			cfg.URL = raw
			path, err := saveConfig(cfg)
			if err != nil {
				return err
			}
			fmt.Fprintf(os.Stderr, "saved Grafana URL %s to %s\n", raw, path)
			return nil
		},
	}
}
