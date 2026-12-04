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

var metricsErrorTypes = regexp.MustCompile(`Exporter errors by type: ([^|]*)\|`)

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
