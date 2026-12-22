# Running on Kubernetes

This page covers health probes and the hosts the metrics port answers, a sidecar setup, the labels the Prometheus Operator adds and dashboard delivery for running plex-exporter on Kubernetes. It is for readers who deploy it with manifests, Helm, Flux or Terraform.

## Probes

These probes are a starting point. The startup and liveness probes ask `GET /healthz`, and the readiness probe asks `GET /readyz`. Both routes answer 200 from the moment the exporter listens until it starts to shut down, as [Knowing the app is alive](monitoring.md#knowing-the-app-is-alive) explains. Plex being unreachable never changes that. `readOnlyRootFilesystem: true` needs no volume for the probes, because the exporter keeps both verdicts in memory.

A ServiceMonitor scrapes each pod at the pod's own IP address, which is the `Host` it sends, and the kubelet probes send the same pod IP. The `env` below lists that IP in `ALLOWED_HOSTS` through the downward API. Kubernetes expands `$(POD_IP)` there because the `POD_IP` entry comes before it. The list also keeps `plex-exporter` for a scraper that dials the Service by name.

The exporter reads Plex for up to 75 seconds before it listens, and every startup check fails until then. The startup probe allows about 90 seconds before it restarts the container, counting from its first check, which runs at once. Kubernetes runs the liveness and readiness probes only after the startup probe passes. Without it, the liveness probe can restart the container on every start while Plex stays slow.

```yaml
    env:
      - name: POD_IP
        valueFrom:
          fieldRef:
            fieldPath: status.podIP
      - name: ALLOWED_HOSTS
        value: "plex-exporter,$(POD_IP)"
    startupProbe:
      httpGet:
        path: /healthz
        port: 9594
      initialDelaySeconds: 0
      periodSeconds: 10
      timeoutSeconds: 5
      failureThreshold: 10
    livenessProbe:
      httpGet:
        path: /healthz
        port: 9594
      initialDelaySeconds: 0
      periodSeconds: 30
      timeoutSeconds: 5
      failureThreshold: 3
    readinessProbe:
      httpGet:
        path: /readyz
        port: 9594
      initialDelaySeconds: 0
      periodSeconds: 30
      timeoutSeconds: 5
      failureThreshold: 3
```

## Running as a sidecar

You can run the exporter as a sidecar in the Plex pod, with `PLEX_URL` set to `http://localhost:32400`.

## Labels the Prometheus Operator adds

The Prometheus Operator adds `pod`, `endpoint` and `container` labels to every scraped series, and the `pod` value changes on each restart. A panel that reads one gauge over a time range therefore shows one entry per old pod until its series ages out.

The shipped dashboard avoids this, because its current-state tiles ask for an instant value rather than a range. To drop those labels at ingestion instead, add this to the ServiceMonitor:

```yaml
    metricRelabelings:
      - action: labeldrop
        regex: (pod|endpoint|container)
```

Do this only for a single-replica deployment. Those labels are what tell one replica's series from another's. Dropping all three on a multi-replica ServiceMonitor gives two replicas identical label sets, which Prometheus [warns against](https://prometheus.io/docs/prometheus/latest/configuration/configuration/#relabel_config). With more than one replica, keep `pod` and aggregate in the query.

## Delivering the dashboard

[Monitoring and alerts](monitoring.md#dashboard) lists the release download and the OCI artifact. The file is a Grafana dashboard resource with `apiVersion: dashboard.grafana.app/v2`, which grafana-operator's `GrafanaDashboard` does not accept. Load it with a `GrafanaManifest` instead, as grafana-operator's [dashboards v2 example](https://grafana.github.io/grafana-operator/docs/examples/manifests/dashboards-v2/) shows. A `GrafanaManifest` takes the dashboard inline and has no URL or OCI source. Copy the `spec` object of the release's `grafana-dashboard.json` in place of the comment below, and copy it again when you move to a new tag.

```yaml
apiVersion: grafana.integreatly.org/v1beta1
kind: GrafanaManifest
metadata:
  name: plex-exporter
spec:
  instanceSelector:
    matchLabels:
      dashboards: grafana
  template:
    apiVersion: dashboard.grafana.app/v2
    kind: Dashboard
    metadata:
      name: plex-exporter
    spec:
      # The spec object of grafana-dashboard.json, unchanged.
```

For a Grafana instance the operator does not manage, also set `namespace` under `template.metadata` to that instance's namespace. You can leave it out when the `Grafana` resource sets `tenantNamespace` in `spec.external`.

If a `GrafanaDashboard` already loads this dashboard from an older tag, keep it on that tag, including in any Renovate rule that bumps it. On grafana-operator v5.25.0, a `GrafanaDashboard` that receives a file in this format deletes the dashboard it manages. The issue is [grafana/grafana-operator#2955](https://github.com/grafana/grafana-operator/issues/2955). Replace it with the `GrafanaManifest` above.

With Terraform, the Grafana provider's [`grafana_apps_dashboard_dashboard_v2`](https://registry.terraform.io/providers/grafana/grafana/latest/docs/resources/apps_dashboard_dashboard_v2) resource takes the file's `spec` object as JSON, and the dashboard's name as `uid`:

```hcl
data "http" "plex_exporter_dashboard" {
  url = "https://github.com/cplieger/plex-exporter/releases/download/<tag>/grafana-dashboard.json"
}

resource "grafana_apps_dashboard_dashboard_v2" "plex_exporter" {
  metadata {
    uid = "plex-exporter"
  }
  spec {
    json = jsonencode(jsondecode(data.http.plex_exporter_dashboard.response_body).spec)
  }
}
```

If you deliver the dashboard through a Flux Kustomization with `postBuild.substitute`, escape every `${...}` in it, because Flux rewrites them. Each is a Grafana variable, such as `${datasource}`, the data source, or `${span}` and `${spanunit}`, which name the time range's length in titles. Write each as `$${...}`, for example `$${datasource}`, or set `kustomize.toolkit.fluxcd.io/substitute: disabled` on the `GrafanaManifest`.
