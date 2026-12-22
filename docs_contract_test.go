package main

import (
	"maps"
	"net"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/server"
)

// The documented Kubernetes probes must ask the routes and the port the
// exporter serves, or a copied manifest restarts a healthy pod.
func TestKubernetesDoc_probes_ask_the_health_route(t *testing.T) {
	t.Setenv("LISTEN_ADDR", "")
	_, port, err := net.SplitHostPort(listenAddr())
	if err != nil {
		t.Fatalf("Setup: default LISTEN_ADDR: %v", err)
	}
	probes := probeManifest(t)
	want := map[string]string{"startupProbe": healthzPath, "livenessProbe": healthzPath, "readinessProbe": "/readyz"}
	if len(probes) != len(want) {
		t.Fatalf("docs/kubernetes.md has the probes %v, want the startup, liveness and readiness probes", slices.Sorted(maps.Keys(probes)))
	}
	for name, path := range want {
		if p := probes[name]; p["path"] != path || p["port"] != port {
			t.Errorf("docs/kubernetes.md %s asks %q on port %q, want %s on %s", name, p["path"], p["port"], path, port)
		}
	}
}

func probeManifest(t *testing.T) map[string]map[string]string {
	t.Helper()
	raw, err := os.ReadFile("docs/kubernetes.md")
	if err != nil {
		t.Fatalf("Setup: read docs/kubernetes.md: %v", err)
	}
	_, section, _ := strings.Cut(string(raw), "\n## Probes\n")
	_, block, opened := strings.Cut(section, "\n```yaml\n")
	block, _, closed := strings.Cut(block, "\n```")
	if !opened || !closed {
		t.Fatal("Setup: docs/kubernetes.md has no yaml example under Probes")
	}
	probes := map[string]map[string]string{}
	var current map[string]string
	indent := 0
	for line := range strings.SplitSeq(block, "\n") {
		trimmed := strings.TrimSpace(line)
		depth := len(line) - len(strings.TrimLeft(line, " "))
		if name, ok := strings.CutSuffix(trimmed, "Probe:"); ok {
			current, indent = map[string]string{}, depth
			probes[name+"Probe"] = current
			continue
		}
		if current == nil || depth <= indent {
			current = nil
			continue
		}
		if key, value, ok := strings.Cut(trimmed, ": "); ok {
			current[key] = value
		}
	}
	return probes
}

var (
	kubernetesStartupReads  = regexp.MustCompile(`reads Plex for up to (\d+) seconds before it listens`)
	kubernetesStartupAllows = regexp.MustCompile(`The startup probe allows about (\d+) seconds`)
)

// The first check runs at initialDelaySeconds and fails at connect, since
// nothing listens before the startup reads end, so the kubelet restarts the
// container failureThreshold - 1 periods after it:
// https://kubernetes.io/docs/concepts/configuration/liveness-readiness-startup-probes/
func TestKubernetesDoc_startup_probe_outlasts_the_startup_reads(t *testing.T) {
	p := probeManifest(t)["startupProbe"]
	setting := func(key string) int {
		n, err := strconv.Atoi(p[key])
		if err != nil {
			t.Fatalf("Setup: startupProbe %s is %q: %v", key, p[key], err)
		}
		return n
	}
	restartAt := time.Duration(setting("initialDelaySeconds")+(setting("failureThreshold")-1)*setting("periodSeconds")) * time.Second
	if budget := server.StartupBudget(); restartAt <= budget {
		t.Errorf("startupProbe restarts the container %v after it starts, the startup reads may take %v: it must give up later than they end", restartAt, budget)
	}
	for _, c := range []struct {
		name string
		pat  *regexp.Regexp
		want time.Duration
	}{
		{"startup_reads", kubernetesStartupReads, server.StartupBudget()},
		{"startup_probe", kubernetesStartupAllows, restartAt},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := docField(t, "docs/kubernetes.md", c.pat); got != wholeSeconds(c.want) {
				t.Errorf("docs/kubernetes.md states %q seconds, want %s", got, wholeSeconds(c.want))
			}
		})
	}
}

// docFields returns pat's captures from path, so the values a document
// states in prose are read from the file a reader reads rather than from a
// copy of them.
func docFields(t *testing.T, path string, pat *regexp.Regexp) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Setup: read %s: %v", path, err)
	}
	m := pat.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatalf("Setup: %s matches no %s; the sentence it states was reworded", path, pat)
	}
	return m[1:]
}

// docField returns pat's one capture from path, so a count or a list stated in
// a document's prose is read from the file a reader reads rather than from a
// copy.
func docField(t *testing.T, path string, pat *regexp.Regexp) string {
	t.Helper()
	return docFields(t, path, pat)[0]
}

func readmeField(t *testing.T, pat *regexp.Regexp) string {
	t.Helper()
	return docField(t, "README.md", pat)
}

var readmeMetricCount = regexp.MustCompile(`serves (\d+) metrics on`)

// CONTRIBUTING.md names raising this count as the sixth edit a new metric
// needs, and it has gone stale on three releases that added one.
func TestREADME_metric_count_matches_the_served_families(t *testing.T) {
	families := readLines(t, "internal/metrics/testdata/families.golden", "\t")
	got, err := strconv.Atoi(readmeField(t, readmeMetricCount))
	if err != nil {
		t.Fatalf("Setup: README metric count: %v", err)
	}
	if got != len(families) {
		t.Errorf("README.md says %d metrics, families.golden lists %d", got, len(families))
	}
}

var readmeAlertCount = regexp.MustCompile(`(\w+) Prometheus alert rules ship`)

// countWords indexes by count the English words the README writes a rule
// count with. A count past its end fails as unreadable rather than as wrong.
var countWords = []string{
	"Zero", "One", "Two", "Three", "Four", "Five", "Six", "Seven", "Eight",
	"Nine", "Ten", "Eleven", "Twelve", "Thirteen", "Fourteen", "Fifteen",
	"Sixteen", "Seventeen", "Eighteen", "Nineteen", "Twenty",
}

func TestREADME_alert_rule_count_matches_the_rule_file(t *testing.T) {
	rules := ruleExprs(t, "alerts/promql.yaml")
	if len(rules) >= len(countWords) {
		t.Fatalf("Setup: %d rules is past countWords; extend it", len(rules))
	}
	if got, want := readmeField(t, readmeAlertCount), countWords[len(rules)]; got != want {
		t.Errorf("README.md says %q alert rules, alerts/promql.yaml holds %d (%s)", got, len(rules), want)
	}
}

// docs/monitoring.md states the rule count twice in prose, and both statements
// went stale when this change set added a rule.
func TestMonitoringDoc_rule_counts_match_the_rule_file(t *testing.T) {
	rules := ruleExprs(t, "alerts/promql.yaml")
	if len(rules) >= len(countWords) {
		t.Fatalf("Setup: %d rules is past countWords; extend it", len(rules))
	}
	want := strings.ToLower(countWords[len(rules)])
	for _, pat := range []*regexp.Regexp{
		regexp.MustCompile(`\| the (\w+) alerts, the`),
		regexp.MustCompile(`The (\w+) PromQL rules in`),
	} {
		if got := docField(t, "docs/monitoring.md", pat); got != want {
			t.Errorf("docs/monitoring.md says %q, alerts/promql.yaml holds %d (%s)", got, len(rules), want)
		}
	}
}

var ruleWindow = regexp.MustCompile(`\[(\d+)([smhd])\]`)

// windowWords spells the unit of each PromQL duration suffix, so a row that
// writes a window in words is read as the window it states.
var windowWords = map[string]string{"s": "second", "m": "minute", "h": "hour", "d": "day"}

// Each row of the summary table in docs/monitoring.md states the window its
// rule evaluates, and a row naming another one misleads whoever sizes the rule
// or tunes it after a missed page. Every range selector in a rule's expression
// is read from alerts/promql.yaml and looked for in that rule's row, as the
// literal the file carries or spelled out in words.
func TestMonitoringDoc_summary_rows_state_the_windows_their_rules_evaluate(t *testing.T) {
	raw, err := os.ReadFile("docs/monitoring.md")
	if err != nil {
		t.Fatalf("Setup: read docs/monitoring.md: %v", err)
	}
	page := string(raw)
	checked := 0
	for name, expr := range ruleExprs(t, "alerts/promql.yaml") {
		windows := ruleWindow.FindAllStringSubmatch(expr, -1)
		if len(windows) == 0 {
			continue
		}
		row := regexp.MustCompile("(?m)^\\| `" + regexp.QuoteMeta(name) + "` \\|(.*)$").FindStringSubmatch(page)
		if row == nil {
			t.Errorf("docs/monitoring.md has no summary row for %s", name)
			continue
		}
		for _, w := range windows {
			unit, ok := windowWords[w[2]]
			if !ok {
				t.Fatalf("Setup: %s evaluates a %q window and windowWords does not spell %q", name, w[0], w[2])
			}
			literal, words := w[1]+w[2], w[1]+" "+unit
			if !strings.Contains(row[1], literal) && !strings.Contains(row[1], words) {
				t.Errorf("%s evaluates a %s window and its docs/monitoring.md row states neither %q nor %q: %s", name, literal, literal, words, strings.TrimSpace(row[1]))
			}
			checked++
		}
	}
	if checked == 0 {
		t.Fatal("Setup: no range selector read from alerts/promql.yaml")
	}
}

var metricsErrorTypes = regexp.MustCompile(`Exporter errors by type: ([^|]*)\|`)

var (
	metricsRefreshFetches = regexp.MustCompile("deadline, by `fetch`: ([^|]*)\\|")
	docParenthetical      = regexp.MustCompile(`\([^)]*\)`)
)

// CONTRIBUTING.md names this row as the second edit a new error type needs, so
// the row is a statement about metrics.ErrorTypes, and nothing else reads it.
func TestMetricsDoc_error_type_row_lists_every_type(t *testing.T) {
	var listed []metrics.ErrorType
	for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(docField(t, "docs/metrics.md", metricsErrorTypes), -1) {
		listed = append(listed, metrics.ErrorType(m[1]))
	}
	slices.Sort(listed)
	if want := slices.Sorted(slices.Values(metrics.ErrorTypes)); !slices.Equal(listed, want) {
		t.Errorf("docs/metrics.md lists the error types %v, want metrics.ErrorTypes %v", listed, want)
	}
}

// The fetch row is the public statement of metrics.RefreshFetches, and a value
// missing from it is a series an operator cannot look up.
func TestMetricsDoc_fetch_row_lists_every_fetch(t *testing.T) {
	// Each value names the gauge it feeds in parentheses, so the
	// enumeration is the identifiers left once those are dropped.
	field := docParenthetical.ReplaceAllString(docField(t, "docs/metrics.md", metricsRefreshFetches), "")
	var listed []string
	for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(field, -1) {
		listed = append(listed, m[1])
	}
	slices.Sort(listed)
	if want := slices.Sorted(slices.Values(metrics.RefreshFetches)); !slices.Equal(listed, want) {
		t.Errorf("docs/metrics.md lists the fetches %v, want metrics.RefreshFetches %v", listed, want)
	}
}

var (
	howItWorksRefresh = regexp.MustCompile(`A refresh cycle has (\d+) seconds for the reads that can fail it and (\d+) seconds for the background pass that follows them, (\d+) seconds in all`)
	howItWorksPoll    = regexp.MustCompile(`A session poll has (\d+) seconds for the session list and (\d+) seconds for the stream metadata read after it, (\d+) seconds in all`)
	howItWorksReads   = regexp.MustCompile(`reads (\w+) background endpoints inside that 5-second refresh, whenever each is due\. Each read has its own (\d+)-second limit, and the background pass as a whole has (\d+) seconds`)
	howItWorksTurn    = regexp.MustCompile(`A refresh read waits for its turn inside its (\d+)-second limit\.`)
)

// wholeSeconds writes d the way docs/how-it-works.md states a bound; a d
// that is not whole seconds is written as d.String(), which no stated figure
// matches.
func wholeSeconds(d time.Duration) string {
	if d%time.Second != 0 {
		return d.String()
	}
	return strconv.Itoa(int(d.Seconds()))
}

// docs/how-it-works.md is where an operator reads how long a refresh and a
// poll may take and how many endpoints a background pass covers, and every
// one of those is a value in Go. It drifted when the two bounds moved,
// because nothing failed while the page disagreed with the code.
func TestHowItWorksDoc_bounds_and_counts_match_the_server_values(t *testing.T) {
	refresh := docFields(t, "docs/how-it-works.md", howItWorksRefresh)
	poll := docFields(t, "docs/how-it-works.md", howItWorksPoll)
	reads := docFields(t, "docs/how-it-works.md", howItWorksReads)
	turn := docField(t, "docs/how-it-works.md", howItWorksTurn)
	if n := server.BackgroundReadCount(); n >= len(countWords) {
		t.Fatalf("Setup: %d background reads is past countWords; extend it", n)
	}
	for _, c := range []struct{ what, got, want string }{
		{"the reads that can fail a refresh", refresh[0], wholeSeconds(server.StartupBudget() - server.BackgroundBudget())},
		{"the background pass inside a refresh", refresh[1], wholeSeconds(server.BackgroundBudget())},
		{"a whole refresh cycle", refresh[2], wholeSeconds(server.StartupBudget())},
		{"the session list read", poll[0], wholeSeconds(server.SessionPollBudget() / 2)},
		{"the metadata fan-out after it", poll[1], wholeSeconds(server.SessionPollBudget() / 2)},
		{"a whole session poll", poll[2], wholeSeconds(server.SessionPollBudget())},
		{"the number of background endpoints", reads[0], strings.ToLower(countWords[server.BackgroundReadCount()])},
		{"each background read's own limit", reads[1], wholeSeconds(server.BackgroundDeadline())},
		{"the limit a refresh read waits for its turn in", turn, wholeSeconds(server.BackgroundDeadline())},
		{"the background pass budget", reads[2], wholeSeconds(server.BackgroundBudget())},
	} {
		if c.got != c.want {
			t.Errorf("docs/how-it-works.md states %s as %q, the code keeps %q", c.what, c.got, c.want)
		}
	}
}
