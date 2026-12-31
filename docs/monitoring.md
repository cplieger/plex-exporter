# Monitoring and alerts

plex-exporter serves a metrics page and ships metric alert rules and a Grafana dashboard for it. Every alert needs a metric store such as Prometheus, and no rule reads the log. This page lists the alert rules, the log lines and the dashboard downloads, for readers who load the rules or import the dashboard.

## What you get

| You run | You get | You set up |
| --- | --- | --- |
| Prometheus, Mimir or VictoriaMetrics, with Alertmanager (the monitoring guide's starting stack) | the thirteen alerts, the `up` series, and with Grafana the bundled dashboard | a scrape job named `plex-exporter` on port 9594, and [`alerts/promql.yaml`](../alerts/promql.yaml) |
| Loki and Alertmanager, no metric store | no alerts: plex-exporter needs a metric store | Prometheus or another metric store, as the [monitoring guide](https://github.com/cplieger/docs/blob/main/docs/monitoring.md) sets up |
| Grafana-managed alerting only | the rules imported into Grafana | a Prometheus data source and the rules of `alerts/promql.yaml` |
| Docker or Unraid only | the Docker healthcheck, which notifies nobody | an uptime prober on `/healthz`, or something that watches Docker health |

## Metrics

The page is always on, at `/metrics` on port 9594, which `LISTEN_ADDR` changes. It has no login, so keep the port on your own network, because its labels carry Plex user names, device names and the titles being played. A scraper that calls it by a name needs that name in `ALLOWED_HOSTS`. [How plex-exporter works](how-it-works.md#when-each-metric-appears) explains when each series appears. [Metrics reference](metrics.md) lists every metric and label.

## Logs

The exporter logs `key=value` text to stderr at the info level. No alert rule reads the log. When a call to Plex gets no usable answer, `error` says why in one sentence. Where one is known, `cause` beside it has a short word for it, such as `refused`, `dns`, `timeout` or `tls`. An answer that refuses the call stands in `error` with its status, such as `401 Unauthorized`. While Plex is unreachable it logs `refresh failed` once for each cause, at `ERROR` for a rejected token, then `refresh recovered` with `failed_for` once Plex answers. The reads of the library list, of Plex's running tasks and of the years of shows do the same, as `library sections read failed`, `activities read failed` and `show years read of library 2 failed`. `history not confirmed` and `history confirmed again` do it for the watch history. A full session tracker logs `session map full, dropping new sessions` once, and `session map has room again` with the number it dropped once a slot frees.

## Alerting

plex-exporter serves Prometheus metrics on `/metrics`, and every alert rule reads them. The thirteen PromQL rules in [`alerts/promql.yaml`](../alerts/promql.yaml) go to Prometheus, the Mimir ruler or vmalert, and no rule reads the container log. [Loading metric alert rules](https://github.com/cplieger/docs/blob/main/docs/monitoring.md#loading-metric-alert-rules) shows how. They cover:

| Alert | Fires when | Severity |
| --- | --- | --- |
| `PlexExporterTargetDown` | no successful scrape of the exporter for 15m, so the scrape itself is failing | warning |
| `PlexExporterTargetAbsent` | the exporter has no `up` series at all for 15m, so the target has left service discovery | warning |
| `PlexExporterAPIUnreachable` | the authenticated Plex API poll reports `plex_http_reachable=0` for 10m, often a revoked or invalid `PLEX_TOKEN` | warning |
| `PlexExporterSessionPollFailing` | `plex_session_poll_reachable=0` for 10m while the rest of the Plex API answers, so every session metric is absent or stale | warning |
| `PlexExporterRouteReadErrors` | at least two `plex_exporter_errors_total` errors of `type` `updater_fetch` or `prefs_fetch` land in 45m at one exporter | warning |
| `PlexExporterCollectionErrors` | `plex_exporter_errors_total` of any other one `type` keeps rising at one exporter for 30m without a 20m break | warning |
| `PlexExporterSessionMapFull` | `plex_sessions_dropped_total` rose in the last 15m: the session tracker is at its cap of 256 and drops new Plex sessions, so the session metrics undercount | warning |
| `PlexExporterRefreshIncomplete` | `plex_refresh_deadline_exceeded_total` rose by about 3 or more in 15m: refresh cycles run out of time before the reads at the end of a cycle, so the three Plex Pass host gauges go absent until a read answers again and a library's item count holds its previous value | warning |
| `PlexExporterLibraryItemsCollapsed` | a library's item count falls more than 50% below its level 1 to 2 hours earlier for 30m, a fall to zero included | warning |
| `PlexExporterLibraryWalkStale` | a library has not been read item by item for 4h plus twice the last pass time, or never since the exporter started 6h ago | warning |
| `PlexExporterWatchHistoryStale` | the watch figures of a library come from a watch history that Plex last confirmed over a day ago, for 15m | warning |
| `PlexExporterLibraryScanOverdue` | Plex scans on a schedule, and has not scanned a library for more than twice its scan interval plus an hour, for 15m | warning |
| `PlexExporterScanScheduleUnknown` | No Plex library scan schedule has been published for an hour, so no scan interval exists and `PlexExporterLibraryScanOverdue` has no threshold to evaluate | warning |

Every rule except the two target rules reads a series the exporter publishes, so all of them go quiet together when it stops being scraped. The two target rules catch that case.

`PlexExporterTargetDown` and `PlexExporterTargetAbsent` must carry a `job` matcher, because they ask whether this exporter is visible at all. Set both to the job name your scrape config uses. Keep the matcher exact rather than a regex. A regex asks whether any matching target is up, so one healthy replica hides a failed one, and the `absent()` result then has no label to route on.

The two target rules need each other. `PlexExporterTargetDown` catches a target that is configured and failing, and keeps its labels so the alert names the instance. `PlexExporterTargetAbsent` catches a target that no longer exists, such as a deleted Kubernetes pod or ServiceMonitor, a dropped scrape target or a removed scrape config. In that case `up` has no series at all, so `up == 0` can never match.

The metric rules need nothing beyond the scrape. The eight exporter series are published from the first scrape, and no setting can turn one off. `plex_library_items`, which `PlexExporterLibraryItemsCollapsed` reads, appears once the exporter has learned the server identity and read a library count.

### Notes on each rule

- `PlexExporterAPIUnreachable`. A rejected token, a 404 or a TLS error at startup keeps the exporter running and reports here, and the log names the cause. The exporter stops at startup only when its configuration is wrong, and `PlexExporterTargetDown` then fires after 15m. It stops when `PLEX_URL` is unset, or when neither `PLEX_TOKEN` nor `PLEX_TOKEN_FILE` supplies a token. It stops when the token file cannot be read or holds only whitespace, or when the token holds a space. It stops when `PLEX_URL` is not an http or https address, has no host, holds a user name or an `@`, or holds a `?` or a `#` and is not the address of Plex's own page. It also stops when the `PLEX_CA_CERT_PATH` file cannot be read, is not an absolute path, is larger than 1 MiB or holds no certificate, when `HTTP_PROXY` or `HTTPS_PROXY` holds a malformed value, or when the listen address cannot be bound.
- `PlexExporterSessionMapFull`. The dropped session is missing, every other series stays healthy and no error counter moves, so `plex_sessions_dropped_total` is the signal, and `plex_sessions_tracked` shows how full the tracker is. Expect either a genuinely large number of concurrent streams or a Plex server minting session keys faster than the tracker reclaims them. A stopped session is reclaimed after 60s, an idle one after 5m. The alert resolves 15m after the last dropped session.
- `PlexExporterRefreshIncomplete`. The reads it leaves unanswered serve `plex_host_cpu_utilization_ratio`, `plex_host_memory_utilization_ratio`, `plex_transmit_bytes_total` and, on the 15m pass that carries it, `plex_library_items`. The three host gauges go absent until a statistics read answers again, because a read that answered nothing withdraws them. `plex_library_items` is the one that keeps an earlier cycle's value, because an item count that did not answer leaves the gauge untouched. This path records no `plex_exporter_errors_total` error and leaves `plex_http_reachable` at 1, because the reads earlier in the same cycle succeeded. A hung read spends the whole 45s budget, so every read left in that cycle misses its own deadline: the two statistics reads on every cycle, plus one item count per library on the cycle that counts items. The threshold of 3 ignores a cycle that only ran slow, which misses the two statistics reads, and is what a hung item count reaches on a one-library server.
- `PlexExporterSessionPollFailing`. The session metrics it leaves absent or stale are `plex_plays_active`, `plex_play_seconds_total` and the bandwidth and bitrate gauges. A poll that fails only while something is playing points at the session payload itself.
- `PlexExporterLibraryWalkStale`. The threshold grows with `plex_library_walk_pass_duration_seconds`, so a large server whose pass takes hours is not paged for its size. The rule needs `process_start_time_seconds`, which the exporter serves from its Go runtime, and it stays quiet for 6h after a restart. The log line `library walk failed` names the library and the error.
- `PlexExporterLibraryScanOverdue`. Plex counts its scan schedule from when the server started, so a restart just before a scan can push the next one almost two intervals out, and the extra hour covers a long scan. The rule reads `plex_server_scheduled_scan_interval_seconds`, which exists only while Scan my library periodically is on, so it never fires while Plex scans only when files change or when you ask. Reading Plex's settings needs the server owner's token, as the rest of plex-exporter does.

  The series is also withheld while the preferences read fails, and while the answer names the schedule in a form this cannot act on. The last good value keeps publishing for 45m in both cases first. `prefs_fetch` moves on both. A 404 Plex wrote for a `/:/prefs` route it does not serve moves no counter, because nothing failed to read: `plex_server_scan_schedule_unknown` goes to 1 instead.

  Settings that name no scan schedule at all withdraw the series at once, with nothing carried. No error counter moves, because nothing failed to read: `plex_server_scan_schedule_unknown` goes to 1 instead. `PlexExporterScanScheduleUnknown` fires an hour later whatever the cause, a Plex that has never named a schedule included. Check `plex_exporter_errors_total{type="prefs_fetch"}` first, then `plex_server_scan_schedule_unknown`, then `PLEX_URL` and any reverse proxy in front of Plex.
- `PlexExporterScanScheduleUnknown`. The series it reads appears once Plex's settings have been read and reads 0 while an answer names the schedule, so the rule needs nothing else from the scrape. It reads 1 for three causes. Two are identical in Plex's answer: a Plex that offers no such setting, and something between the exporter and Plex serving a trimmed settings list. The third is a Plex that answers 404 on the settings route, which `plex_exporter_errors_total{type="prefs_fetch"}` does not count, because nothing failed to read. All three leave `PlexExporterLibraryScanOverdue` with no interval to join on, so that rule stops evaluating for every library while the schedule is unknown.

  The rule reads the state and not the exporter's history of it: `plex_server_scan_schedule_unknown == 1` held for an hour. One sample decides it, because an exporter that starts while the schedule is already unknown has no earlier answer to compare against, and a rule needing an earlier 0 would stay silent for as long as such a fault lasted, a restart or an image bump during one included. The settings read runs every 15m, so the hour spans four reads and no single odd answer pages. It also fires for a Plex that offers no such setting, which is a case to silence rather than repair, and it resolves only when an answer names a schedule again. A settings read that keeps failing withdraws this series after 45m and raises `prefs_fetch` instead, so the two never name the same fault.
- `PlexExporterLibraryItemsCollapsed`. A fall to zero is covered too. The exporter publishes `plex_library_items=0` once it reads a library as empty, so the drop is a full 100%. A library whose count cannot be read is a different condition and does not fire here. The series holds its last value and the failed fetch raises `plex_exporter_errors_total{type="library_items"}`, which `PlexExporterCollectionErrors` carries.

  A published count is the `totalSize` field of a 200 that carried an envelope. An envelope that omits the field is indistinguishable from an explicit `totalSize: 0`, so such an answer publishes 0 and reaches this rule rather than the read-error one. An answer carrying no envelope at all is the read error.

  The count is read every 15m and that rule needs a 20m error rate held for 30m. The window is wider than the cadence, so a count that fails on every pass holds the rate up with no break and pages about an hour after the first failure, not after 30m.
- `PlexExporterRouteReadErrors` and `PlexExporterCollectionErrors`. Most failed reads raise their own `type`, so the label names what could not be read, with one exception. The server refresh raises `refresh` for either of the two reads it can fail on, the provider list and the server identity, so that label does not say which. The Plex Pass host statistics raise `resources` and `bandwidth`, one per read, and a read that raises either withdraws its gauges until one answers again: `plex_host_cpu_utilization_ratio` and `plex_host_memory_utilization_ratio` for `resources`, `plex_transmit_bytes_total` for `bandwidth`. So those series go absent on a failed read rather than serving the last value read. An answer that carries no row raises no type at all and withdraws the same gauges: a Plex Pass server holding no sample in the window and something between the exporter and Plex trimming the rows send one and the same empty answer, and no read can tell them apart, so absence is the only claim it supports. The blank "Plex Pass data stale" tile and `PlexExporterRefreshIncomplete` are what reach an operator there. Neither type is raised by the 404 Plex writes for a server without Plex Pass, where nothing failed to read, and neither is raised by a 404 that carries no Plex protocol header, which is a reverse proxy or a wrong `PLEX_URL` answering instead of Plex: these two reads run on every 5-second refresh, so `updater_fetch` and `prefs_fetch` are the labels that carry that answer to an operator.

  The types are split over the two rules by what one failing read can put in a window. One window and one threshold cannot serve cadences that run from a 5-second poll to a 6-hour backoff. `PlexExporterRouteReadErrors` holds `updater_fetch` and `prefs_fetch`, the two reads that run every 15m and record at most one error per run. Its 45m window spans three runs of either, so two errors mean a fault that outlived a run. A single failed read never reaches that threshold.

  `library_items` runs on the same 15m cadence and still sits on the collection rule. It records once per failing library and once per item-count query inside one pass. It also records for a library section whose id Plex's own rating-key rule refuses, and two readers on a one-minute clock check that: the providers refresh records one per refused directory each minute, and the sections read records one per refused section each minute, so a single refused id contributes two a minute. A rising `library_items` with no library in the metrics therefore points at a refused id rather than at an item count. A single failed pass could put two errors in a 45m window on its own. Its 15m item count is the slowest clock the collection rule carries, and the 20m window is sized for it: a window as long as that cadence reads zero once per pass, which restarts the 30m wait every time.

  `PlexExporterCollectionErrors` holds every other type and asks for a fault that lasts rather than counting events. The 20m error rate has to stay above zero for 30m without a break. So two `sessions_fetch` errors ten seconds apart reach neither rule, where a count over 45m would have paged on them and stayed firing for 45m after the fault ended. A watch-history read failing on every five-minute tick reaches the second rule after 30m. `resources` and `bandwidth` run on every 5-second refresh cycle, so either failing for 30m pages there too.

  Two reads cannot hold the rate up for 30m. `library_walk` errors once an hour at most on its hourly loop, and `PlexExporterLibraryWalkStale` is what reports a walk that stops completing. `history_fetch` records on a bootstrap backoff that doubles from 5m to 6h, so from the fourth retry its gaps exceed the 20m rate window. Its first attempts are inside it: failures at 0, 5m, 15m and 35m, each counted on the scrape after it, hold the rate up with no break, so `PlexExporterCollectionErrors` pages on a failing bootstrap at 31m. From the fourth retry on it reaches no rule in this file, so read `plex_exporter_errors_total{type="history_fetch"}` for that state.

  Both rules count per exporter, grouping on `job` and `instance`, so one error at each of two exporters reaches neither threshold.

  Two labels need a word of their own, `updater_fetch` and `prefs_fetch`. Both stay quiet on a 404 Plex writes for a route it does not serve, such as a server with no updater route. Both raise their label on an answer Plex does not send, either a 404 without Plex's protocol header or an answer with no `MediaContainer`. Either means a reverse proxy or a wrong `PLEX_URL` replied.

  `prefs_fetch` also covers three preferences answers. Scanning can be on without a usable interval. The schedule setting can be named in a form this cannot act on. The answer can carry no settings at all, which Plex's own answer never does. An answer that carries settings but no scan schedule among them raises nothing, and the scan-interval series goes absent on the next scrape.

  Both reads show on the counter, on the dashboard's Failed reads by type panel, and as an alert. The log lines `update status unavailable` and `server preferences unavailable` name the read and the error.

One exporter per Plex server is the supported shape. Two exporters scraping the same server make `PlexExporterLibraryWalkStale` and `PlexExporterLibraryScanOverdue` fail to evaluate rather than fire. Both sides of their `on (server, server_id)` join then carry two series for one server. The ruler refuses the duplicate match group as many-to-many matching, so neither rule alerts at all.

Seven of the other rules name no `job` anywhere in their expression, so they evaluate per exporter. The ones whose subject is a library or the server report that subject once per exporter. Only the two target rules, the two collection rules and `PlexExporterLibraryWalkStale` scope to a job. Making those two joins work with more than one exporter is a later change to these rules.

Thresholds, the `for:` windows and the `severity` labels are starting points.

## Dashboard

[`grafana-dashboard.json`](../grafana-dashboard.json) imports as the Plex Exporter dashboard and needs Grafana 13.2 or newer. It has six tabs:

- Overview shows the Plex version, the streams and transcodes running now and the items added in the selected range. Below them, a Needs attention row appears only while something needs you.
  - One tile each covers an exporter that is not scraped, Plex or its session poll being unreachable, a full session tracker and a refresh that did not finish its reads. One tile each covers a library that lost most of its items, has not been read or is overdue for a Plex scan. One tile each covers reads that kept failing at some point in the selected range, stale or hidden watch history, skipped libraries, items with no size and a Plex update.
  - A tile with a matching alert rule below shows while that alert fires, because it reads the rule's `ALERTS` series, which Prometheus and the Mimir ruler both store beside your metrics. Watch history stale is the exception. It also shows before its alert, in orange, once Plex has given no watch history for half an hour. While it shows, delete no film because the dashboard says that nobody has watched it. After it has gone, wait until Watch history from, on Storage cleanup, shows a time after Plex came back. Failed reads shows when `PlexExporterRouteReadErrors` or `PlexExporterCollectionErrors` fired at any point in the selected range and counts every failed read in that range.
  - On a Prometheus that does not run these rules, no `ALERTS` series exists. The tile then checks the rule's condition itself, and shows a minute or two after the alert would have fired. The plex-exporter tile then finds the exporters by the metrics they sent, so it needs no `job` name.
  - The tab also shows the active streams with how each video transcode runs and their bandwidth beside the bitrate of the media they play. A server with Plex Pass also gets the host's CPU and memory.
- Libraries shows the library totals and, below them, a tile for each item type you have. It shows each library's size, averages and how long ago it last gained an item, was scanned and was read. It also shows the scans, analysis and metadata tasks Plex is running now. It shows the storage and items each library added in the selected range, also as a share of its size. Two charts then show that change over the range, one band per library stacked on the others, and the 10 newest items follow. It also shows storage by resolution and codec.
- Storage cleanup shows the space held by items nobody has played and by extra versions. It shows each library's space by when it was last watched, and a bar links to that library's unplayed items in Plex Web. Plex lists what your own account has not played there, so the list can be longer than the never-played figure, which counts every account. It also shows the 10 largest items in each library with when anyone last played them, and how old the watch history behind these figures is. [How plex-exporter works](how-it-works.md#when-each-metric-appears) explains when the watch figures appear.
- Streaming history shows the watch time in the selected range by user and by library, and the 20 most watched shows, films and tracks, each show counted whole. It also shows the hours watched by delivery method and by home or remote network, in bars an hour long at 24 hours and a day long at 30 days, and the bandwidth by network. Watch time is an estimate from the 5-second session check and goes back only as far as your Prometheus keeps metrics.
- Transcoding shows the hours of video transcoding over the range by where Plex decoded and encoded the video, the share encoded on hardware, and the transcode hours by player, codec and resolution.
- Exporter health shows how long the last full library pass took, the Plex request retries in the range and any failed reads by type. It also shows the libraries with items of unknown size, each library's last read, the sessions it tracks against its cap of 256 and the Plex Pass fetches that ran out of time. Together they show what plex-exporter could read. A broken read state shows as a tile on Overview.

A title over the selected range names its length, such as Items added in 7 days, and says the range instead while the data source cannot answer.

The Library variable filters the Libraries and Storage cleanup tabs by library. Plex numbers libraries per server, so with several servers selected one choice shows that library number on each of them. With several servers selected, every per-library row and bar names its server before the library. Two libraries with the same name on one server show their library number after the name, such as `Movies (id 2)`. Two servers that report the same name are selected together by the Server variable, and each shows the first eight characters of its server ID after the name, such as `home (id 3f2a9c1e)`.

The dashboard is versioned with the app. The `grafana-dashboard.json` of release `<tag>` matches the metrics that image serves. The file sets `metadata.name` to `plex-exporter`, which Grafana uses as the dashboard UID. Because the name stays the same from release to release, a re-import over the existing one, or a file provider reading the newer file, updates it in place. Pin it the way you pin the image, with the tag of the image you run.

On Grafana 13.1 or older, use the `grafana-dashboard.json` of release [v4.1.3](https://github.com/cplieger/plex-exporter/releases/tag/v4.1.3), the last one in the older dashboard format. That file gets no further changes, so you maintain it yourself.

Each release attaches the file and its checksum:

- `https://github.com/cplieger/plex-exporter/releases/download/<tag>/grafana-dashboard.json`, which works as the Grafana Helm chart's `dashboards.<provider>.<name>.url` with `curlOptions: "-sLf"`, because the release URL redirects, or as a Terraform `http` data source.
- `https://github.com/cplieger/plex-exporter/releases/download/<tag>/grafana-dashboard.json.sha256` beside it.

Renovate can keep the URL current with its `github-releases` datasource. The same file is also the OCI artifact `ghcr.io/cplieger/plex-exporter/dashboard:<tag>`, with the artifact type `application/vnd.grafana.dashboard.v2+json`. [Running on Kubernetes](kubernetes.md#delivering-the-dashboard) shows how to load the file with grafana-operator and with Terraform.

The tiles that show the current state ask for an instant value rather than a range. So when a label splits a series, such as a new `version` after a Plex upgrade, each tile still shows one row.

The Libraries not read tile also reads `process_start_time_seconds`, so that like its alert it waits 6 hours after the exporter starts. Keep the `process_*` series in your scrape, or that tile never shows.

## Knowing the app is alive

| Route | Method | Port | Login | Answers |
| --- | --- | --- | --- | --- |
| `/healthz` | `GET`, `HEAD` | 9594, or the port in `LISTEN_ADDR` | none | `200 {"status":"ok"}`, or `503 {"status":"unhealthy","reasons":[...]}` |
| `/readyz` | `GET`, `HEAD` | the same port | none | `200 {"status":"ok"}` from the moment the metrics server listens, whether or not Plex answers, or `503 {"status":"unhealthy","reasons":[...]}` from the start of a shutdown |
| `/metrics` | `GET`, `HEAD` | the same port | none, so keep the port on your network | Prometheus text format, gzipped when the scraper asks for it |

**What healthy means.** `/healthz` is healthy from the moment the exporter's metrics server listens until it starts to shut down, as long as each of its five loops turns. One that hangs makes it unhealthy, and `reasons` names it: the read of the sessions after 75 seconds, that of the server after 90, the forgetting of ended sessions after 3 minutes, the libraries after 13 and the watch history after 23. These times are longer than a slow answer of Plex may take, so a Plex that hangs makes nothing unhealthy. The log has `health.loop.stalled` with the `loop_id` then, and `health.loop.resumed` when the loop turns again, which makes the exporter healthy too. A loop that stays where it is needs a restart. Ask `/readyz` when you only want to know that the port answers. The exporter keeps this verdict in memory, so a read-only root filesystem never makes it unhealthy. Plex being unreachable, a rejected token included, never makes it unhealthy. That shows on `/metrics` as `plex_http_reachable` at `0` and in the log.

**Hosts.** The port answers every request that calls it by an IP address or `localhost`. A name, such as `plex-exporter` for the target `plex-exporter:9594`, has to be listed in `ALLOWED_HOSTS`, as [Who may read the metrics](configuration.md#who-may-read-the-metrics) says. Any other name gets `403` with the code `host_not_allowed`, and the log shows `httpserver: host not allowed` with the `host` it sent.

**Docker health.** The image checks itself every 30 seconds with `/plex-exporter health`, which asks `/healthz` on the container's loopback, or on the address `LISTEN_ADDR` names. Docker marks the container unhealthy after 3 failures, and allows 15 seconds after a start. Docker's health status notifies nobody on its own, and Docker does not restart an unhealthy container.

**Who is told.**

| You run | A dead app | A wedged app |
| --- | --- | --- |
| Prometheus with this app's rules | `PlexExporterTargetDown`, or `PlexExporterTargetAbsent` once the target is gone | `PlexExporterTargetDown` when the page stops answering, `PlexExporterLibraryWalkStale` when the library reads stop. When another loop hangs, the page goes on with old figures, and an uptime prober on `/healthz` or something that watches Docker health tells it |
| Loki only | an uptime prober on `/healthz` | the same |
| Docker or Unraid only | an uptime prober on `/healthz`, or something that watches Docker health | the same |

**Probing from outside.** Check `GET http://<host>:9594/healthz`, and pass on status 200 only. When `<host>` is a name other than `localhost`, list it in `ALLOWED_HOSTS`. Do not match the body. Use a 5-second timeout, check every 60 seconds, alert after 3 failures, and wait 15 seconds after a first start. On Kubernetes, the readiness probe asks `/readyz` instead, and [Running on Kubernetes](kubernetes.md#probes) shows all three probes.
