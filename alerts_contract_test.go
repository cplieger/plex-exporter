package main

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/cplieger/go/masked"
	"github.com/cplieger/plex-exporter/internal/metrics"
	"github.com/cplieger/plex-exporter/internal/plex"
	"github.com/cplieger/plex-exporter/internal/server"
)

// releasedAlerts maps every alert name a release has shipped to "" while
// alerts/promql.yaml still holds it, or to why it was removed. Dropping a
// rule is then a decision written here, never an accident of an edit.
var releasedAlerts = map[string]string{
	"PlexExporterTargetDown":            "",
	"PlexExporterTargetAbsent":          "",
	"PlexExporterAPIUnreachable":        "",
	"PlexExporterSessionPollFailing":    "",
	"PlexExporterRouteReadErrors":       "",
	"PlexExporterCollectionErrors":      "",
	"PlexExporterLibraryItemsCollapsed": "",
	"PlexExporterLibraryWalkStale":      "",
	"PlexExporterLibraryScanOverdue":    "",
	"PlexExporterScanScheduleUnknown":   "",
	"PlexExporterSessionMapFull":        "",
	"PlexExporterRefreshIncomplete":     "",
	"PlexExporterFatalError":            "removed: a refused start keeps the exporter running, so PlexExporterAPIUnreachable reports it",
}

var alertLine = regexp.MustCompile(`(?m)^\s*- alert: (\S+)$`)

// ruleExprs returns each alert's expression in a PromQL rule file.
func ruleExprs(t *testing.T, path string) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("Setup: read %s: %v", path, err)
	}
	out := map[string]string{}
	for _, block := range strings.Split(string(raw), "- alert: ")[1:] {
		name, rest, _ := strings.Cut(block, "\n")
		_, expr, _ := strings.Cut(rest, "expr:")
		expr, _, _ = strings.Cut(expr, "for:")
		out[strings.TrimSpace(name)] = strings.TrimPrefix(strings.TrimSpace(expr), ">")
	}
	return out
}

func TestAlerts_one_rule_file(t *testing.T) {
	files, err := filepath.Glob("alerts/*.yaml")
	if err != nil {
		t.Fatalf("Setup: glob: %v", err)
	}
	var rules []string
	for _, f := range files {
		if !strings.HasSuffix(f, "_test.yaml") {
			rules = append(rules, f)
		}
	}
	if !slices.Equal(rules, []string{"alerts/promql.yaml"}) {
		t.Errorf("rule files = %v, want only alerts/promql.yaml", rules)
	}
}

func TestAlerts_released_names_are_kept_or_removed_on_purpose(t *testing.T) {
	shipped := ruleExprs(t, "alerts/promql.yaml")
	for name := range shipped {
		if why, ok := releasedAlerts[name]; !ok {
			t.Errorf("%s is not in releasedAlerts; add it as kept", name)
		} else if why != "" {
			t.Errorf("%s is listed as %q but alerts/promql.yaml still holds it", name, why)
		}
	}
	for name, why := range releasedAlerts {
		if _, ok := shipped[name]; why == "" && !ok {
			t.Errorf("%s was released and is gone from alerts/promql.yaml; list why in releasedAlerts", name)
		}
	}
	files, err := filepath.Glob("alerts/*.yaml")
	if err != nil {
		t.Fatalf("Setup: glob: %v", err)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatalf("Setup: read %s: %v", f, err)
		}
		for _, m := range alertLine.FindAllStringSubmatch(string(raw), -1) {
			if why := releasedAlerts[m[1]]; why != "" {
				t.Errorf("%s defines %s, which is %s", f, m[1], why)
			}
		}
	}
}

// publishedFamilies returns every family the exporter's /metrics page can
// carry, read from the registry run serves.
func publishedFamilies(t *testing.T) []string {
	t.Helper()
	client, err := plex.NewClient(plex.Options{ServerURL: "http://192.0.2.1:32400", Token: masked.NewSecret("test-token")})
	if err != nil {
		t.Fatalf("Setup: plex client: %v", err)
	}
	fams, err := newRegistry(server.New(client)).Gather(t.Context())
	if err != nil {
		t.Fatalf("Setup: gather: %v", err)
	}
	names := make([]string, 0, len(fams))
	for _, f := range fams {
		names = append(names, f.Name)
	}
	return names
}

// A rule that reads a series the exporter no longer publishes goes silent
// without an error, so every metric a rule reads must be one it serves.
func TestAlerts_rules_read_only_published_series(t *testing.T) {
	published := publishedFamilies(t)
	if !slices.Contains(published, "process_start_time_seconds") {
		t.Fatalf("Setup: process_start_time_seconds missing from %v", published)
	}
	for name, expr := range ruleExprs(t, "alerts/promql.yaml") {
		for _, m := range promqlMetrics(expr) {
			if m != "up" && !slices.Contains(published, m) {
				t.Errorf("%s reads %s, which the exporter does not publish", name, m)
			}
		}
	}
}

var typeSelector = regexp.MustCompile(`type(=~|!~)"([^"]*)"`)

// ruleSelectsType reports whether expr's `type` matcher selects typ. PromQL
// anchors a regex matcher at both ends, which is why the pattern is wrapped.
func ruleSelectsType(t *testing.T, expr, typ string) bool {
	t.Helper()
	m := typeSelector.FindStringSubmatch(expr)
	if m == nil {
		t.Fatalf("Setup: no type matcher in %q", expr)
	}
	re, err := regexp.Compile("^(?:" + m[2] + ")$")
	if err != nil {
		t.Fatalf("Setup: compile %q: %v", m[2], err)
	}
	if m[1] == "!~" {
		return !re.MatchString(typ)
	}
	return re.MatchString(typ)
}

// The two collection rules divide the error types between them by regex, one
// listing its types and the other negating that list. A type selected by
// neither reaches no operator, and one selected by both pages twice on one
// fault, so the division has to stay total and disjoint as types are added.
// The other direction matters as much: a selector naming a type the exporter
// no longer emits leaves its rule watching a label nothing publishes, which a
// rename produces and nothing else here would catch.
func TestAlerts_collection_rules_select_every_error_type_once(t *testing.T) {
	const routeRead, collection = "PlexExporterRouteReadErrors", "PlexExporterCollectionErrors"
	exprs := ruleExprs(t, "alerts/promql.yaml")
	for _, name := range []string{routeRead, collection} {
		if _, ok := exprs[name]; !ok {
			t.Fatalf("Setup: %s missing from alerts/promql.yaml", name)
		}
	}
	if len(metrics.ErrorTypes) == 0 {
		t.Fatal("Setup: metrics.ErrorTypes is empty")
	}
	for _, typ := range metrics.ErrorTypes {
		var by []string
		for _, name := range []string{routeRead, collection} {
			if ruleSelectsType(t, exprs[name], typ) {
				by = append(by, name)
			}
		}
		if len(by) != 1 {
			t.Errorf("type %q is selected by %v, want exactly one of the two collection rules", typ, by)
		}
	}
	for _, name := range []string{routeRead, collection} {
		m := typeSelector.FindStringSubmatch(exprs[name])
		if m == nil {
			t.Fatalf("Setup: no type matcher in %q", exprs[name])
		}
		for listed := range strings.SplitSeq(m[2], "|") {
			if !slices.Contains(metrics.ErrorTypes, listed) {
				t.Errorf("%s names type %q, which metrics.ErrorTypes does not hold", name, listed)
			}
		}
	}
}

// PlexExporterCollectionErrors is a name releases have already shipped, so an
// Alertmanager route, inhibition or silence holding it lives in operator
// configs this repo does not ship and cannot update. It keeps the negating
// selector for that reason: every type it carried before the narrow rule was
// split out still matches it, and the narrow rule takes the new name.
func TestAlerts_the_shipped_collection_rule_keeps_the_negating_selector(t *testing.T) {
	const released = "PlexExporterCollectionErrors"
	expr, ok := ruleExprs(t, "alerts/promql.yaml")[released]
	if !ok {
		t.Fatalf("Setup: %s missing from alerts/promql.yaml", released)
	}
	m := typeSelector.FindStringSubmatch(expr)
	if m == nil {
		t.Fatalf("Setup: no type matcher in %q", expr)
	}
	if m[1] != "!~" {
		t.Errorf("%s selects type%s%q, want the negating selector so every type it already carried keeps reaching it", released, m[1], m[2])
	}
}
