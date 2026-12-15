# Contributing to plex-exporter

The [shared rules](https://github.com/cplieger/.github/blob/main/CONTRIBUTING.md) for commits, releases, synced files and checks apply here.

## Rules

- A new metric needs six edits. Add its descriptor in `internal/metrics/descs.go`, list it in `AllDescs`, emit it from the collector in `internal/server/collect.go`, regenerate `internal/metrics/testdata/families.golden` with `UPDATE_GOLDEN=1 go test ./internal/metrics/`, add its row to the metrics tables in `docs/metrics.md` and raise the metric count in the README's `## Monitoring` section.
- A new `type` value for `plex_exporter_errors_total` is a `metrics.ErrorType` constant, listed in `metrics.ErrorTypes` and in that metric's row in `docs/metrics.md`. The list declares the metric's values, and a type it does not hold is never served. It also joins one of the two collection rules in `alerts/promql.yaml`, and the choice belongs to whoever adds it: a type whose read records at most one error per run and runs no faster than every 15 minutes goes into `PlexExporterRouteReadErrors`'s `type=~` selector, which its negation in `PlexExporterCollectionErrors` then excludes there; every other type is carried by `PlexExporterCollectionErrors` with no edit to either selector. Add the new type to the notes on those two rules in `docs/monitoring.md`, and give it an arm in the errors breakdown panel of `grafana-dashboard.json`, which renames every type to a reader's name. Expect a test to fail when a type is carried by neither rule or by both, or when the panel renames a set other than `metrics.ErrorTypes`.
- A new value for `stream_type`, `media_type`, `location` or a resolution label goes into its allowlist in `internal/metrics/descs.go` and into `docs/metrics.md`. An unlisted value is reported as `other`.
- The rules in `alerts/` and the panels in `grafana-dashboard.json` match metric names and label names as text. Update them with any rename. A test fails when a rule reads a metric or a label the exporter does not serve, when a panel reads a metric name it does not serve, and when an alert has no firing case in `alerts/promql_test.yaml` or is missing from `Released` in `alerts_contract_test.go`. The family golden fails on any change to a family's name, type, HELP text or labels. No test checks the label names a panel reads, so update them by hand with a label rename.
- Save a `grafana-dashboard.json` change made in the Grafana UI with Export, then Export as code, choosing the V2 Resource model.
- When code holds both, take the `Server` mutex before the session tracker's lock, because the reverse order can deadlock. A function passed to `Tracker.UpdateLibraryLabels` runs under the tracker's lock, so it must not call `recordError` or anything that locks `Server`.

## Releases

Renaming or removing a metric or a label is breaking. Mark such a commit with `!`, because a consumer's query returns nothing where it returned data and no release note repairs a query that no longer matches.

Changing when a series appears, changing a shipped alert expression or changing a dashboard variable is not breaking and takes no `!`, because the query still matches and a user who reloads the shipped `alerts/` and `grafana-dashboard.json` files is whole. Each of those changes owes a release-note line saying what to check after upgrading.

This exporter has known deployments outside this repository, so a change in either group owes that line whether or not it owes a `!`.

A change to `grafana-dashboard.json` takes `fix:` or `feat:`. Under `chore:` or `docs:` it replaces the dashboard's OCI artifact at the current version tags, and the GitHub Release keeps the old file.
