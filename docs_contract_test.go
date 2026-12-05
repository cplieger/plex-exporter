package main

import (
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cplieger/plex-exporter/internal/metrics"
)

// The documented Kubernetes probes must ask the route the exporter serves,
// or a copied manifest restarts a healthy pod.
func TestKubernetesDoc_probes_ask_the_health_route(t *testing.T) {
	raw, err := os.ReadFile("docs/kubernetes.md")
	if err != nil {
		t.Fatalf("Setup: read docs/kubernetes.md: %v", err)
	}
	paths := regexp.MustCompile(`(?m)^\s*path: (\S+)$`).FindAllStringSubmatch(string(raw), -1)
	if len(paths) < 2 {
		t.Fatalf("found %d probe paths in docs/kubernetes.md, want the liveness and readiness probes", len(paths))
	}
	for _, p := range paths {
		if p[1] != healthzPath {
			t.Errorf("docs/kubernetes.md probes %s, want %s", p[1], healthzPath)
		}
	}
}

// docField returns pat's one capture from path, so a count or a list stated in
// a document's prose is read from the file a reader reads rather than from a
// copy.
func docField(t *testing.T, path string, pat *regexp.Regexp) string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Setup: read %s: %v", path, err)
	}
	m := pat.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatalf("Setup: %s matches no %s; the sentence it states was reworded", path, pat)
	}
	return m[1]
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
	var listed []string
	for _, m := range regexp.MustCompile("`([a-z_]+)`").FindAllStringSubmatch(docField(t, "docs/metrics.md", metricsErrorTypes), -1) {
		listed = append(listed, m[1])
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
