package main

import (
	"os"
	"regexp"
	"strconv"
	"testing"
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

// readmeField returns pat's one capture from the README, so a count stated in
// its prose is read from the file a reader reads rather than from a copy.
func readmeField(t *testing.T, pat *regexp.Regexp) string {
	t.Helper()
	raw, err := os.ReadFile("README.md")
	if err != nil {
		t.Fatalf("Setup: read README.md: %v", err)
	}
	m := pat.FindStringSubmatch(string(raw))
	if m == nil {
		t.Fatalf("Setup: README.md matches no %s; the sentence it counts was reworded", pat)
	}
	return m[1]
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
