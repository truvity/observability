// The platform-alerts groups for Argo CD, External Secrets Operator and AWS
// Controllers for Kubernetes, and the Kargo controller rules: every alert
// with the exact MetricsQL, hold time, severity and the annotations an
// on-call reads, read back from the goldens.
//
// The metric names come from each component's own metrics endpoint, and the
// expressions were run against a real single-node VictoriaMetrics with
// hand-built healthy and broken series (the healthy ones, a failure older than
// the window, an isolated error, another namespace's series and a stage that
// is Progressing must stay silent; the broken ones fire, and an `absent` rule
// fires only once its series is gone).
package tests

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

type alertRow struct{ expr, hold, severity string }

// groupAlerts reads one group's alerts out of a golden, asserting the
// annotations every alert must carry.
func groupAlerts(t *testing.T, golden, group string) map[string]alertRow {
	t.Helper()
	out := map[string]alertRow{}
	for _, doc := range splitDocs(t, golden) {
		var rule vmRuleDoc
		if yaml.Unmarshal(doc, &rule) != nil || rule.Kind != "VMRule" {
			continue
		}
		for _, g := range rule.Spec.Groups {
			if g.Name != group {
				continue
			}
			for _, r := range g.Rules {
				out[r.Alert] = alertRow{strings.Join(strings.Fields(r.Expr), " "), r.For, r.Labels["severity"]}
				assert.NotEmpty(t, r.Annotations["summary"], r.Alert)
				assert.NotEmpty(t, r.Annotations["description"], r.Alert)
				if !strings.HasSuffix(golden, "kargo-defaults.yaml") { // that case sets no runbookBaseUrl
					assert.Equal(t, "https://runbooks.example.com/"+r.Alert, r.Annotations["runbook_url"], r.Alert)
				}
			}
		}
	}
	return out
}

func labelsOf(t *testing.T, golden, group, alert string) map[string]string {
	t.Helper()
	for _, doc := range splitDocs(t, golden) {
		var rule vmRuleDoc
		if yaml.Unmarshal(doc, &rule) != nil || rule.Kind != "VMRule" {
			continue
		}
		for _, g := range rule.Spec.Groups {
			for _, r := range g.Rules {
				if g.Name == group && r.Alert == alert {
					return r.Labels
				}
			}
		}
	}
	t.Fatalf("no %s in %s", alert, group)
	return nil
}

// absentGuard is the expression `platform-alerts.absentGuard` renders for a
// non-empty clusterLabel and the default `absentLookback` of 1d: per cluster
// (and per `by` label) a series that was there within the lookback and is
// not now, or the whole-store absent() when it never existed in the window.
//
// The middle line is the unlabelled source (#514): history without the
// cluster label, nothing current, and no labelled history the first line
// already answers for.
func absentGuard(sel, cur string, by ...string) string {
	l := strings.Join(append([]string{"k8s_cluster_name"}, by...), ", ")
	with := func(m string) string {
		if strings.HasSuffix(sel, "}") {
			return strings.TrimSuffix(sel, "}") + `, ` + m + `}`
		}
		return sel + `{` + m + `}`
	}
	sc, su := with(`k8s_cluster_name!=""`), with(`k8s_cluster_name=""`)
	return `(group by (` + l + `) (max_over_time(` + sc + `[1d])) unless group by (` + l + `) (` + sc + cur + `)) or ` +
		`((group by (` + l + `) (max_over_time(` + su + `[1d])) unless ignoring (k8s_cluster_name) group by (` + l + `) (max_over_time(` + sc + `[1d])))` +
		` unless ignoring (k8s_cluster_name) group by (` + l + `) (` + sel + cur + `)) or ` +
		`(absent(` + sel + cur + `) unless on() group(max_over_time(` + sel + `[1d])))`
}

func TestArgoCDAlertsRenderTheirExpressions(t *testing.T) {
	const c = "k8s_cluster_name"
	want := map[string]alertRow{
		"ArgoCDAppSyncFailed": {`sum by (` + c + `, k8s_namespace_name, name, project, dest_server, phase) (` +
			` increase_pure(argocd_app_sync_total{job=~"argocd-.*-metrics", phase=~"Failed|Error"}[10m]) ) > 0`, "1m", "warning"},
		"ArgoCDAppUnhealthy": {`max by (` + c + `, k8s_namespace_name, name, project, dest_server, health_status) (` +
			` argocd_app_info{job=~"argocd-.*-metrics", health_status=~"Degraded|Missing|Unknown"} )`, "15m", "warning"},
		"ArgoCDAppOutOfSync": {`max by (` + c + `, k8s_namespace_name, name, project, dest_server) (` +
			` argocd_app_info{job=~"argocd-.*-metrics", sync_status="OutOfSync"} )`, "30m", "warning"},
		"ArgoCDClusterConnectionLost": {`min by (` + c + `, k8s_namespace_name, server) (` +
			`argocd_cluster_connection_status{job=~"argocd-.*-metrics"}) < 1`, "5m", "critical"},
		"ArgoCDGitFetchFailing": {`sum by (` + c + `, k8s_namespace_name, repo) (` +
			` increase_pure(argocd_git_fetch_fail_total{job=~"argocd-.*-metrics"}[10m]) ) >= 3`, "5m", "warning"},
		"ArgoCDMetricsAbsent": {absentGuard(`argocd_app_info{job=~"argocd-.*-metrics"}`, ""), "15m", "warning"},
	}
	assert.Equal(t, want, groupAlerts(t, "golden/platform-alerts/argocd.yaml", "platform-alerts.argocd"))
}

func TestESOAlertsRenderTheirExpressions(t *testing.T) {
	const c = "k8s_cluster_name"
	want := map[string]alertRow{
		// Per webhook Service (`job`), not per pod: while another replica
		// answers it serves admission, so one pod down is only a warning.
		"ESOWebhookDown": {`max by (` + c + `, namespace, job) (up{namespace="external-secrets", job=~"external-secrets-webhook.*"}) == 0`, "5m", "critical"},
		"ESOWebhookReplicaDown": {`(max by (` + c + `, namespace, job, pod) (up{namespace="external-secrets", job=~"external-secrets-webhook.*"}) == 0)` +
			` and on (` + c + `, namespace, job)` +
			` (max by (` + c + `, namespace, job) (up{namespace="external-secrets", job=~"external-secrets-webhook.*"}) == 1)`, "5m", "warning"},
		"ESOWebhookAbsent": {absentGuard(`up{namespace="external-secrets", job=~"external-secrets-webhook.*"}`, "", "job"), "5m", "critical"},
		"ESOExternalSecretNotReady": {`max by (` + c + `, exported_namespace, name) (` +
			` externalsecret_status_condition{condition="Ready", status="False"} ) == 1`, "15m", "warning"},
		"ESOSecretStoreNotReady": {`max by (` + c + `, exported_namespace, name) (` +
			` secretstore_status_condition{condition="Ready", status="False"} ) == 1`, "10m", "warning"},
		"ESOClusterSecretStoreNotReady": {`max by (` + c + `, name) (` +
			` clustersecretstore_status_condition{condition="Ready", status="False"} ) == 1`, "10m", "warning"},
		"ESOReconcileErrors": {`sum by (` + c + `, k8s_namespace_name, controller) (` +
			` increase(controller_runtime_reconcile_errors_total{namespace="external-secrets"}[15m]) ) > 0`, "15m", "warning"},
		"ESOProviderAPIErrors": {`sum by (` + c + `, k8s_namespace_name, provider) (` +
			` increase(externalsecret_provider_api_calls_count{status="error"}[10m]) ) > 0`, "10m", "warning"},
		"ESOWorkqueueStuck": {`max by (` + c + `, k8s_namespace_name, name) (workqueue_depth{namespace="external-secrets"}) > 0`, "30m", "warning"},
		"ESOMetricsAbsent":  {absentGuard(`up{namespace="external-secrets"}`, ""), "15m", "warning"},
	}
	assert.Equal(t, want, groupAlerts(t, "golden/platform-alerts/eso.yaml", "platform-alerts.eso"))
}

func TestACKAlertsRenderTheirExpressions(t *testing.T) {
	const c = "k8s_cluster_name"
	want := map[string]alertRow{
		// Per controller (`job`), not per pod: a standby replica that holds
		// the lease keeps reconciling, so one pod down is only a warning.
		"ACKControllerDown": {`max by (` + c + `, namespace, job) (up{namespace=~"ack-.*"}) == 0`, "5m", "critical"},
		"ACKControllerReplicaDown": {`(max by (` + c + `, namespace, job, pod) (up{namespace=~"ack-.*"}) == 0)` +
			` unless on (` + c + `, namespace, job)` +
			` (max by (` + c + `, namespace, job) (up{namespace=~"ack-.*"}) == 0)`, "5m", "warning"},
		"ACKControllerAbsent": {absentGuard(`up{namespace=~"ack-.*"}`, "", "namespace"), "10m", "critical"},
		"ACKReconcileErrors": {`sum by (` + c + `, namespace, controller) (` +
			` increase(controller_runtime_reconcile_errors_total{namespace=~"ack-.*"}[15m]) ) > 0`, "15m", "warning"},
		// The group's terminal coverage, on by default (#524): no ACK
		// controller metric says an object is terminal.
		"ACKResourceTerminal": {`max by (` + c + `, customresource_group, customresource_kind, namespace, name) (` +
			` ack_resource_condition{type="ACK.Terminal"} ) == 1`, "15m", "warning"},
		"ACKResourceConditionsAbsent": {absentGuard(`ack_resource_condition`, ""), "30m", "warning"},
		"ACKReconcilePanics": {`sum by (` + c + `, namespace, controller) (` +
			` increase(controller_runtime_reconcile_panics_total{namespace=~"ack-.*"}[15m]) ) > 0`, "1m", "warning"},
	}
	assert.Equal(t, want, groupAlerts(t, "golden/platform-alerts/ack.yaml", "platform-alerts.ack"))

	// Naming the controllers' namespaces turns the deadman into one `absent`
	// each, so a missing controller among several is seen; the down and error
	// rules still read the selector.
	named := groupAlerts(t, "golden/platform-alerts/ack-expected-namespaces.yaml", "platform-alerts.ack")
	const union = `up{namespace=~"example-ack-one|example-ack-two"}`
	clause := func(ns string) string {
		hist := func(m string) string {
			return `label_replace(group by (k8s_cluster_name) ` +
				`(max_over_time(up{namespace=~"example-ack-one|example-ack-two", k8s_cluster_name` + m + `""}[1d])), "namespace", "` + ns + `", "", "")`
		}
		return `(` + hist("!=") + ` ` +
			`unless group by (k8s_cluster_name, namespace) (up{namespace="` + ns + `", k8s_cluster_name!=""})) or ` +
			`((` + hist("=") + ` unless ignoring (k8s_cluster_name) ` + hist("!=") + `) ` +
			`unless ignoring (k8s_cluster_name) group by (k8s_cluster_name, namespace) (up{namespace="` + ns + `"})) or ` +
			`(absent(up{namespace="` + ns + `"}) unless on() group(max_over_time(` + union + `[1d])))`
	}
	assert.Equal(t, clause("example-ack-one")+` or `+clause("example-ack-two"), strings.Join(strings.Fields(named["ACKControllerAbsent"].expr), " "))
	assert.Contains(t, named["ACKControllerDown"].expr, `namespace=~"example-ack-.*"`)
}

// The per-object terminal-condition alert and its deadman are the group's
// terminal coverage and on with it (#524); every key of `terminalCondition`
// reaches the rules, and `enabled: false` drops both. The counter alert
// ACKTerminalReconcileErrors is opt-in: an ACK controller never moves
// controller-runtime's terminal-error counter.
func TestACKTerminalConditionIsOnByDefault(t *testing.T) {
	const c = "k8s_cluster_name"
	def := groupAlerts(t, "golden/platform-alerts/ack.yaml", "platform-alerts.ack")
	assert.Contains(t, def, "ACKResourceTerminal")
	assert.Contains(t, def, "ACKResourceConditionsAbsent")
	assert.NotContains(t, def, "ACKTerminalReconcileErrors")

	got := groupAlerts(t, "golden/platform-alerts/ack-terminal-condition.yaml", "platform-alerts.ack")
	assert.Equal(t, alertRow{`max by (` + c + `, customresource_group, customresource_kind, namespace, name) (` +
		` ack_resource_condition{type="ACK.Terminal", namespace=~"team-.*"} ) == 1`, "30m", "critical"}, got["ACKResourceTerminal"])
	assert.Equal(t, alertRow{absentGuard(`ack_resource_condition`, ""), "1h", "warning"}, got["ACKResourceConditionsAbsent"])

	off := groupAlerts(t, "golden/platform-alerts/ack-terminal-condition-off.yaml", "platform-alerts.ack")
	assert.NotContains(t, off, "ACKResourceTerminal")
	assert.NotContains(t, off, "ACKResourceConditionsAbsent")
	assert.NotContains(t, off, "ACKTerminalReconcileErrors")
}

func TestKargoControllerRulesAreOffUntilSwitchedOn(t *testing.T) {
	const c = "k8s_cluster_name"
	// The group alone, at its defaults, renders only the three it always did.
	def := groupAlerts(t, "golden/platform-alerts/kargo-defaults.yaml", "platform-alerts.kargo")
	assert.Len(t, def, 3)
	for _, a := range []string{"KargoControllerAbsent", "KargoControllerReconcileErrors", "KargoControllerWorkqueueStuck"} {
		assert.NotContains(t, def, a, "a controller rule is off by default")
	}

	got := groupAlerts(t, "golden/platform-alerts/kargo-controller.yaml", "platform-alerts.kargo")
	assert.Len(t, got, 6)
	assert.Equal(t, alertRow{absentGuard(`up{job="kargo-controller-metrics"}`, " == 1"), "5m", "critical"}, got["KargoControllerAbsent"])
	assert.Equal(t, alertRow{`sum by (` + c + `, k8s_namespace_name, controller) (` +
		` increase(controller_runtime_reconcile_errors_total{job="kargo-controller-metrics"}[15m]) ) > 0`, "15m", "warning"},
		got["KargoControllerReconcileErrors"])
	assert.Equal(t, alertRow{`max by (` + c + `, k8s_namespace_name, name) (workqueue_depth{job="kargo-controller-metrics"}) > 0`, "30m", "warning"},
		got["KargoControllerWorkqueueStuck"])
}

// With `keepClusterLabel` the series' own cluster label survives on every
// rule that aggregates by it, and the common label is left off. The `absent`
// guards are per cluster and keep their own cluster label too, whatever
// `keepClusterLabel` says: the common label would stamp every cluster with
// the store's. Every value in this
// case is off its default, so the golden also shows each one reaches the rule.
func TestPlatformComponentAlertsKeepTheSeriesClusterLabel(t *testing.T) {
	const g = "golden/platform-alerts/platform-components-shared-store.yaml"
	for _, tc := range []struct{ group, alert string }{
		{"platform-alerts.argocd", "ArgoCDAppUnhealthy"},
		{"platform-alerts.argocd", "ArgoCDClusterConnectionLost"},
		{"platform-alerts.eso", "ESOExternalSecretNotReady"},
		{"platform-alerts.eso", "ESOWebhookDown"},
		{"platform-alerts.eso", "ESOWebhookReplicaDown"},
		{"platform-alerts.ack", "ACKControllerDown"},
		{"platform-alerts.ack", "ACKControllerReplicaDown"},
		{"platform-alerts.ack", "ACKReconcileErrors"},
		{"platform-alerts.kargo", "KargoControllerReconcileErrors"},
		{"platform-alerts.argocd", "ArgoCDMetricsAbsent"},
		{"platform-alerts.eso", "ESOWebhookAbsent"},
		{"platform-alerts.eso", "ESOMetricsAbsent"},
		{"platform-alerts.ack", "ACKControllerAbsent"},
		{"platform-alerts.kargo", "KargoControllerAbsent"},
	} {
		assert.NotContains(t, labelsOf(t, g, tc.group, tc.alert), "k8s_cluster_name", tc.alert)
	}

	ack := groupAlerts(t, g, "platform-alerts.ack")
	require.Contains(t, ack, "ACKTerminalReconcileErrors")
	assert.Equal(t, alertRow{`sum by (k8s_cluster_name, namespace, controller) (` +
		` increase(controller_runtime_terminal_reconcile_errors_total{namespace=~"example-ack-.*"}[2h]) ) > 0`, "3m", "info"},
		ack["ACKTerminalReconcileErrors"])
	argo := groupAlerts(t, g, "platform-alerts.argocd")
	assert.NotContains(t, argo, "ArgoCDAppOutOfSync", "outOfSync.enabled: false drops the rule")
	assert.Equal(t, `sum by (k8s_cluster_name, k8s_namespace_name, repo) ( increase_pure(argocd_git_fetch_fail_total{job=~"example-argocd-.*"}[20m]) ) >= 5`,
		argo["ArgoCDGitFetchFailing"].expr)
	assert.Equal(t, "warning", argo["ArgoCDClusterConnectionLost"].severity, "the group's `severity` moved")
}
