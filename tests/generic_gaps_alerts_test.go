// The platform-alerts groups that close the generic gaps for product
// namespaces: envoyRoutes, certificates, restarts and workloadAbsent, plus
// the backup rules' own namespace selector. Every alert with the exact
// MetricsQL, hold time and severity, read back from the goldens.
//
// The metric names and labels were read off a live store (Envoy Gateway's
// `envoy_cluster_upstream_rq_xx` / `_rq_time_bucket` per `httproute/...`
// cluster, cert-manager's `certmanager_certificate_*` with the Certificate's
// namespace in `exported_namespace`, kube-state-metrics' pod and Deployment
// series), and each expression was evaluated against it before it was written.
package tests

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGenericGapsRenderTheirExpressions(t *testing.T) {
	const c = "k8s_cluster_name"
	const g = "golden/platform-alerts/generic-gaps.yaml"
	const sel = `job=~"envoy-gateway-system/envoy-proxy", envoy_cluster_name=~"httproute/.*"`
	traffic := `sum by (` + c + `, envoy_cluster_name) (rate(envoy_cluster_upstream_rq_xx{` + sel + `}[5m]))`
	ratio := func(th string) string {
		return `sum by (` + c + `, envoy_cluster_name) (rate(envoy_cluster_upstream_rq_xx{` + sel + `, envoy_response_code_class="5"}[5m])) / ` +
			traffic + ` > ` + th + ` and on (` + c + `, envoy_cluster_name) ` + traffic + ` >= 0.1`
	}
	p99 := func(th string) string {
		return `histogram_quantile(0.99, sum by (` + c + `, envoy_cluster_name, le) (rate(envoy_cluster_upstream_rq_time_bucket{` + sel + `}[5m]))) > ` + th +
			` and on (` + c + `, envoy_cluster_name) ` + traffic + ` >= 0.1`
	}
	// The time left against the smaller of the fixed days and a fraction
	// of the renewal window (#532); the fixed days alone without a renewal
	// series.
	exp := func(days, ratio string) string {
		e := `max by (` + c + `, exported_namespace, name) (` +
			`certmanager_certificate_expiration_timestamp_seconds{exported_namespace=~"^(platform)$"} > 0)`
		r := `max by (` + c + `, exported_namespace, name) (` +
			`certmanager_certificate_renewal_timestamp_seconds{exported_namespace=~"^(platform)$"} > 0)`
		return e + ` - time() < ( clamp_max((` + e + ` - ` + r + `) * ` + ratio + `, ` + days + ` * 86400) or ` +
			e + ` * 0 + ` + days + ` * 86400 )`
	}

	ready := `certmanager_certificate_ready_status{exported_namespace=~"^(platform)$", condition="True"}`
	oom := `kube_pod_container_status_last_terminated_reason{namespace=~"^(product-a)$", reason="OOMKilled"}`
	restarts := func(w string) string {
		return `increase(kube_pod_container_status_restarts_total{namespace=~"^(product-a)$"}[` + w + `])`
	}
	pod := c + `, namespace, pod, container`
	dep := c + `, namespace, deployment`
	const prod = `{namespace=~"^(product-a|product-b)$"}`
	// #523: the pod rules gain their pod's workload (an `or on (...)` join
	// that keeps every series), the Deployment rule the Deployment's.
	const none = `owner_name!~"<none>|"`
	const toWorkload = `, "workload_kind", "$1", "owner_kind", "(.+)"), "workload", "$1", "owner_name", "(.+)")`
	owners := `topk by (` + c + `, namespace, pod) (1, max by (` + c + `, namespace, pod, workload_kind, workload) (` +
		`label_replace(label_replace(kube_pod_owner{owner_kind!~"ReplicaSet|<none>|", ` + none + `}` + toWorkload +
		` or label_replace(label_replace(max by (` + c + `, namespace, pod, replicaset) (` +
		`label_replace(kube_pod_owner{owner_kind="ReplicaSet", ` + none + `}, "replicaset", "$1", "owner_name", "(.+)"))` +
		` * on (` + c + `, namespace, replicaset) group_left(owner_kind, owner_name)` +
		` topk by (` + c + `, namespace, replicaset) (1, max by (` + c + `, namespace, replicaset, owner_kind, owner_name) (` +
		`kube_replicaset_owner{owner_kind!~"<none>|", ` + none + `}))` + toWorkload + `))`
	withPod := func(x string) string {
		return `(` + x + `) * on (` + c + `, namespace, pod) group_left(workload_kind, workload) ` + owners + ` or on (` + c + `, namespace, pod) (` + x + `)`
	}
	withDeployment := func(x string) string {
		return `label_replace(label_replace((` + x + `), "workload_kind", "Deployment", "deployment", ".+"), "workload", "$1", "deployment", "(.+)")`
	}

	cases := map[string]map[string]alertRow{
		"platform-alerts.envoy-routes": {
			"EnvoyRoute5xxRatioHigh":       {ratio("0.05"), "10m", "warning"},
			"EnvoyRoute5xxRatioCritical":   {ratio("0.25"), "10m", "critical"},
			"EnvoyRouteP99LatencyHigh":     {p99("2000"), "10m", "warning"},
			"EnvoyRouteP99LatencyCritical": {p99("10000"), "10m", "critical"},
			"EnvoyUpstreamConnectFailures": {
				`sum by (` + c + `, namespace, pod, envoy_cluster_name) (increase(envoy_cluster_upstream_cx_connect_fail{` +
					`job=~"envoy-gateway-system/envoy-proxy", envoy_cluster_name=~"(http|tls|grpc|tcp)route/.*"}[5m])) > 3`, "5m", "warning"},
			"EnvoyOutlierEjections": {
				`sum by (` + c + `, namespace, pod, envoy_cluster_name) (increase(envoy_cluster_outlier_detection_ejections_enforced_total{` +
					`job=~"envoy-gateway-system/envoy-proxy", envoy_cluster_name=~"(http|tls|grpc|tcp)route/.*"}[10m])) > 0`, "10m", "warning"},
			"EnvoyProxyCrashed": {
				`max by (` + pod + `) (kube_pod_container_status_last_terminated_exitcode{namespace=~".*", container="envoy"} != 0)` +
					` and on (` + pod + `) max by (` + pod + `) (increase(kube_pod_container_status_restarts_total{namespace=~".*", container="envoy"}[15m])) > 0`,
				"", "warning"},
		},
		"platform-alerts.certificates": {
			"CertificateExpiringSoon":   {exp("14", "0.5"), "", "warning"},
			"CertificateExpiryCritical": {exp("3", "0.1"), "", "critical"},
			"CertificateNotReady": {
				`max by (` + c + `, exported_namespace, name) (` + ready + `) == 0`, "15m", "warning"},
		},
		"platform-alerts.restarts": {
			"ContainerOOMKilled": {
				withPod(`max by (` + pod + `) (` + oom + ` == 1) and on (` + pod + `) max by (` + pod + `) (` + restarts("15m") + `) > 0`),
				"", "warning"},
			"ContainerRestartingOften": {withPod(`max by (` + pod + `) (` + restarts("1h") + `) > 5`), "", "warning"},
			"ContainerProcessOOMKilled": {
				withPod(`max by (` + pod + `) (increase(container_oom_events_total{namespace=~"^(product-a)$", container!="", container!="POD"}[15m])) > 0` +
					` unless on (` + pod + `) (max by (` + pod + `) (` + oom + ` == 1) and on (` + pod + `) max by (` + pod + `) (` + restarts("15m") + `) > 0)`),
				"2m", "warning"},
			"ContainerRestartingSlowly": {
				withPod(`count_over_time((max by (` + pod + `) (increase(kube_pod_container_status_restarts_total{` +
					`namespace=~"^(product-a)$", namespace!~"arc-.*|ci-.*"}[30m])) > 0)[6h:30m]) > 3`),
				"15m", "warning"},
		},
		"platform-alerts.workload-absent": {
			"DeploymentNoAvailableReplicas": {
				withDeployment(`max by (` + dep + `) (kube_deployment_status_replicas_available` + prod + `) == 0` +
					` and on (` + dep + `) max by (` + dep + `) (kube_deployment_spec_replicas` + prod + `) > 0`),
				"10m", "critical"},
		},
	}
	for group, want := range cases {
		got := groupAlerts(t, g, group)
		assert.Equal(t, want, got, group)
	}

	// The backup rules read their own selector, not the top-level one.
	for name, a := range groupAlerts(t, g, "platform-alerts.backups") {
		assert.Contains(t, a.expr, `namespace=~"^(platform|product-a)$"`, name)
		assert.NotContains(t, a.expr, `namespace=~"^(platform)$"`, name)
	}
}

func TestGenericGapsKeepTheSeriesClusterLabel(t *testing.T) {
	const g = "golden/platform-alerts/generic-gaps-shared-store.yaml"
	for group, alert := range map[string]string{
		"platform-alerts.envoy-routes":    "EnvoyRoute5xxRatioHigh",
		"platform-alerts.certificates":    "CertificateNotReady",
		"platform-alerts.restarts":        "ContainerOOMKilled",
		"platform-alerts.workload-absent": "DeploymentNoAvailableReplicas",
		"platform-alerts.backups":         "CronJobNotSucceeding",
	} {
		labels := labelsOf(t, g, group, alert)
		require.NotNil(t, labels)
		assert.NotContains(t, labels, "k8s_cluster_name", alert)
	}
}

// The slow crash loop alert skips CI runner namespaces by default, and an
// emptied exclusion renders no exclusion matcher at all.
func TestSlowRestartsNamespaceExclusion(t *testing.T) {
	const group = "platform-alerts.restarts"
	def := groupAlerts(t, "golden/platform-alerts/generic-gaps.yaml", group)["ContainerRestartingSlowly"]
	assert.Contains(t, def.expr, `namespace!~"arc-.*|ci-.*"`)
	assert.Contains(t, def.expr, `[30m])) > 0)[6h:30m]) > 3`)

	open := groupAlerts(t, "golden/platform-alerts/slow-restarts-unfiltered.yaml", group)["ContainerRestartingSlowly"]
	assert.NotContains(t, open.expr, `namespace!~`)
	assert.Contains(t, open.expr, `[30m])) > 0)[12h:30m]) > 5`)
	assert.Equal(t, "15m", open.hold)
}
