// The platform-alerts `nats` group: every alert it renders, with the exact
// MetricsQL, hold time, severity and the annotations an on-call reads.
//
// The metric names in these expressions were read off a live store that
// scrapes prometheus-nats-exporter 0.20.x (`-varz -connz -routez -jsz`),
// not guessed; values.yaml lists them. The expressions were also run
// against a real single-node VictoriaMetrics with hand-built healthy and
// broken series (see the pull request that added the group).
package tests

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

const natsMissing = `(group by (k8s_cluster_name, k8s_namespace_name, pod) (max_over_time(up{job="nats/nats"}[1h]))` +
	` unless on (k8s_cluster_name, pod) group by (k8s_cluster_name, pod) (up{job="nats/nats"}))`

func TestNATSAlertsRenderTheirExpressions(t *testing.T) {
	const c = "k8s_cluster_name"
	want := map[string]struct{ expr, hold, severity string }{
		// up == 0, or a broker that reported within brokerLookback and has
		// no target now (a Pending pod has no IP, #528): gated on its pod
		// still existing where kube-state-metrics lists the namespace.
		"NATSBrokerDown": {
			`(max by (` + c + `, k8s_namespace_name, pod) (up{job="nats/nats"}) == 0) or ` +
				`(` + natsMissing + ` and on (` + c + `, pod) group by (` + c + `, pod) (kube_pod_info{namespace="nats"})) or ` +
				`(` + natsMissing + ` unless on (` + c + `) group by (` + c + `) (kube_pod_info{namespace="nats"}))`, "5m", "critical"},
		"NATSClusterRoutesMissing": {
			`max by (` + c + `, k8s_namespace_name, pod) (nats_varz_routes{job="nats/nats"}) < (` +
				` max by (` + c + `, k8s_namespace_name, pod) (nats_varz_jetstream_meta_cluster_size{job="nats/nats"} - 1) *` +
				` max by (` + c + `, k8s_namespace_name, pod) (nats_varz_cluster_pool_size{job="nats/nats"}) )`, "10m", "warning"},
		"NATSJetStreamNoMetaLeader": {
			`max by (` + c + `, k8s_namespace_name, pod) (nats_server_total_streams{job="nats/nats", meta_leader=""}) or` +
				` max by (` + c + `, k8s_namespace_name, pod) (nats_varz_jetstream_meta_leader{job="nats/nats", value=""})`, "5m", "critical"},
		"NATSStreamNoLeader": {
			`max by (` + c + `, k8s_namespace_name, account, stream_name) (nats_stream_total_messages{job="nats/nats", stream_leader=""})`, "5m", "critical"},
		"NATSConsumerBacklogGrowing": {
			`max by (` + c + `, k8s_namespace_name, account, stream_name, consumer_name) (` +
				` (delta(nats_consumer_num_pending{job="nats/nats"}[15m]) > 0) and` +
				` (min_over_time(nats_consumer_num_pending{job="nats/nats"}[15m]) > 100) )`, "5m", "warning"},
		"NATSSlowConsumers": {
			`max by (` + c + `, k8s_namespace_name, pod) (increase(nats_varz_slow_consumers{job="nats/nats"}[10m])) > 0`, "5m", "warning"},
		"NATSJetStreamStorageHigh": {
			`max by (` + c + `, k8s_namespace_name, pod) (nats_varz_jetstream_stats_storage{job="nats/nats"}) /` +
				` (max by (` + c + `, k8s_namespace_name, pod) (nats_varz_jetstream_config_max_storage{job="nats/nats"}) > 0) > 0.8`, "15m", "warning"},
		"NATSMemoryNearLimit": {
			`max by (` + c + `, k8s_namespace_name, pod) (container_memory_working_set_bytes{namespace="nats", container="nats"}) /` +
				` max by (` + c + `, k8s_namespace_name, pod) (kube_pod_container_resource_limits{namespace="nats", container="nats", resource="memory"})` +
				` > 0.9`, "10m", "warning"},
		"NATSMetricsAbsent": {
			absentGuard(`up{job="nats/nats"}`, ""), "30m", "warning"},
	}

	got := map[string]bool{}
	for _, doc := range splitDocs(t, "golden/platform-alerts/nats.yaml") {
		var rule vmRuleDoc
		if yaml.Unmarshal(doc, &rule) != nil || rule.Kind != "VMRule" {
			continue
		}
		for _, g := range rule.Spec.Groups {
			require.Equal(t, "platform-alerts.nats", g.Name)
			for _, r := range g.Rules {
				w, ok := want[r.Alert]
				require.Truef(t, ok, "unexpected alert %s", r.Alert)
				got[r.Alert] = true
				assert.Equal(t, w.expr, strings.Join(strings.Fields(r.Expr), " "), r.Alert)
				assert.Equal(t, w.hold, r.For, r.Alert)
				assert.Equal(t, w.severity, r.Labels["severity"], r.Alert)
				assert.NotEmpty(t, r.Annotations["summary"], r.Alert)
				assert.NotEmpty(t, r.Annotations["description"], r.Alert)
				assert.Equal(t, "https://runbooks.example.com/"+r.Alert, r.Annotations["runbook_url"], r.Alert)
			}
		}
	}
	assert.Len(t, got, len(want))
}

// NATSConsumerStalled is opt-in (`stalled.enabled`): outstanding work
// (pending + ack-pending) above `minPending` for the whole window while the
// ack floor does not move, one alert per consumer identity however many
// brokers report it, with excluded consumers left out of every selector.
func TestNATSConsumerStalledIsOptIn(t *testing.T) {
	const c = "k8s_cluster_name"
	def := groupAlerts(t, "golden/platform-alerts/nats.yaml", "platform-alerts.nats")
	assert.NotContains(t, def, "NATSConsumerStalled")

	const sel = `{job="nats/nats", consumer_name!~"nightly-.*"}`
	const id = c + `, account, stream_name, consumer_name`
	const byID = c + `, k8s_namespace_name, account, stream_name, consumer_name`
	got := groupAlerts(t, "golden/platform-alerts/nats-stalled.yaml", "platform-alerts.nats")
	assert.Equal(t, alertRow{`( max by (` + byID + `) (` +
		` min_over_time(nats_consumer_num_pending` + sel + `[30m]) +` +
		` min_over_time(nats_consumer_num_ack_pending` + sel + `[30m]) ) > 100 )` +
		` and on (` + id + `)` +
		` ( max by (` + byID + `) ( delta(nats_consumer_ack_floor_consumer_seq` + sel + `[30m]) ) <= 0 )`, "15m", "warning"},
		got["NATSConsumerStalled"])
	assert.Equal(t, def["NATSConsumerBacklogGrowing"], got["NATSConsumerBacklogGrowing"])
}
