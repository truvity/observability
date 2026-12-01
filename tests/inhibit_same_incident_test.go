// The built-in inhibit rule is same-incident (docs/notifications.md,
// "Inhibition"; issue #515).
//
// The rule it replaced matched ANY critical against ANY warning with the
// same cluster and namespace. Its label guard kept a missing label from
// widening it install-wide, but nothing tied the two alerts to one cause:
// a database critical silenced a certificate warning in the same namespace
// for as long as the critical fired. The default is now a critical
// silencing only the warning with the same `alert_family` and
// `alert_resource` (and cluster), both always guarded. The broad rule is
// the opt-in `inhibit.namespaceWide`.
//
// These tests evaluate the rendered `inhibit_rules` the way Alertmanager
// does — matchers anchored, a label missing on an alert read as "", and
// `equal` comparing those values — against pairs of alerts, for every
// rendered Alertmanager config of both charts.
package tests

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type amInhibitRule struct {
	SourceMatchers []string
	TargetMatchers []string
	Equal          []string
}

var amMatcherRe = regexp.MustCompile(`^\s*([a-zA-Z_][a-zA-Z0-9_]*)\s*(=~|!~|!=|=)\s*"(.*)"\s*$`)

// matcherMatches is Alertmanager's matcher semantics for the
// `label <op> "value"` form the charts render: a missing label is "",
// and a regular expression is fully anchored.
func matcherMatches(t *testing.T, m string, labels map[string]string) bool {
	t.Helper()
	p := amMatcherRe.FindStringSubmatch(m)
	require.NotNil(t, p, "unparsable matcher %q", m)
	name, op, val := p[1], p[2], strings.ReplaceAll(p[3], `\"`, `"`)
	got := labels[name]
	switch op {
	case "=":
		return got == val
	case "!=":
		return got != val
	case "=~":
		return regexp.MustCompile("^(?:" + val + ")$").MatchString(got)
	default: // !~
		return !regexp.MustCompile("^(?:" + val + ")$").MatchString(got)
	}
}

func allMatch(t *testing.T, ms []string, labels map[string]string) bool {
	for _, m := range ms {
		if !matcherMatches(t, m, labels) {
			return false
		}
	}
	return true
}

// inhibits reports whether `source`, firing, inhibits `target` under one
// of the rules — Alertmanager's inhibitor: target matchers on the target,
// source matchers on the source, and every `equal` label the same ("" for
// missing, so missing on both is equal).
func inhibits(t *testing.T, rules []amInhibitRule, source, target map[string]string) bool {
	for _, r := range rules {
		if !allMatch(t, r.TargetMatchers, target) || !allMatch(t, r.SourceMatchers, source) {
			continue
		}
		equal := true
		for _, l := range r.Equal {
			if source[l] != target[l] {
				equal = false
				break
			}
		}
		if equal {
			return true
		}
	}
	return false
}

func renderedInhibitRules(t *testing.T, golden string) ([]amInhibitRule, bool) {
	t.Helper()
	var hasAM bool
	for _, d := range renderedDocs(t, golden) {
		if d["kind"] == "VMAlertmanager" {
			hasAM = true
		}
	}
	if !hasAM {
		return nil, false
	}
	var out []amInhibitRule
	for _, r := range alertmanagerConfig(t, golden).InhibitRules {
		out = append(out, amInhibitRule{r.SourceMatchers, r.TargetMatchers, r.Equal})
	}
	return out, true
}

func alert(kv ...string) map[string]string {
	m := map[string]string{}
	for i := 0; i+1 < len(kv); i += 2 {
		m[kv[i]] = kv[i+1]
	}
	return m
}

// The pairs every default render must decide the same way.
var sameIncidentCases = []struct {
	name     string
	source   map[string]string
	target   map[string]string
	inhibits bool
}{
	{
		// The reproduction of #515: unrelated incidents, same namespace.
		name: "unrelated critical and warning in one namespace",
		source: alert("alertname", "AuditDatabaseUnavailable", "severity", "critical",
			"k8s_cluster_name", "example", "k8s_namespace_name", "app", "database", "db-a"),
		target: alert("alertname", "AuditCertificateRenewalFailed", "severity", "warning",
			"k8s_cluster_name", "example", "k8s_namespace_name", "app", "certificate", "cert-b"),
	},
	{
		name: "different families, same resource",
		source: alert("alertname", "EnvoyRoute5xxRatioCritical", "severity", "critical", "k8s_cluster_name", "example",
			"alert_family", "EnvoyRoute5xxRatio", "alert_resource", "httproute/app/web/rule/0"),
		target: alert("alertname", "EnvoyRouteP99LatencyHigh", "severity", "warning", "k8s_cluster_name", "example",
			"alert_family", "EnvoyRouteP99Latency", "alert_resource", "httproute/app/web/rule/0"),
	},
	{
		name: "same family and resource",
		source: alert("alertname", "EnvoyRoute5xxRatioCritical", "severity", "critical", "k8s_cluster_name", "example",
			"k8s_namespace_name", "app", "alert_family", "EnvoyRoute5xxRatio", "alert_resource", "httproute/app/web/rule/0"),
		target: alert("alertname", "EnvoyRoute5xxRatioHigh", "severity", "warning", "k8s_cluster_name", "example",
			"k8s_namespace_name", "app", "alert_family", "EnvoyRoute5xxRatio", "alert_resource", "httproute/app/web/rule/0"),
		inhibits: true,
	},
	{
		name: "same family, same alertname at two severities",
		source: alert("alertname", "KubePersistentVolumeFillingUp", "severity", "critical", "k8s_cluster_name", "example",
			"alert_family", "KubePersistentVolumeFillingUp", "alert_resource", "app/data-0"),
		target: alert("alertname", "KubePersistentVolumeFillingUp", "severity", "warning", "k8s_cluster_name", "example",
			"alert_family", "KubePersistentVolumeFillingUp", "alert_resource", "app/data-0"),
		inhibits: true,
	},
	{
		name: "same family, resource A against resource B",
		source: alert("alertname", "NodeMemoryPressureCritical", "severity", "critical", "k8s_cluster_name", "example",
			"alert_family", "NodeMemoryPressure", "alert_resource", "node-a"),
		target: alert("alertname", "NodeMemoryPressureHigh", "severity", "warning", "k8s_cluster_name", "example",
			"alert_family", "NodeMemoryPressure", "alert_resource", "node-b"),
	},
	{
		name: "same family and resource, another cluster",
		source: alert("severity", "critical", "k8s_cluster_name", "one",
			"alert_family", "NodeMemoryPressure", "alert_resource", "node-a"),
		target: alert("severity", "warning", "k8s_cluster_name", "two",
			"alert_family", "NodeMemoryPressure", "alert_resource", "node-a"),
	},
	{
		name:   "resource identity missing on both",
		source: alert("severity", "critical", "k8s_cluster_name", "example", "k8s_namespace_name", "app", "alert_family", "CertificateExpiry"),
		target: alert("severity", "warning", "k8s_cluster_name", "example", "k8s_namespace_name", "app", "alert_family", "CertificateExpiry"),
	},
	{
		name:   "family missing on both",
		source: alert("severity", "critical", "k8s_cluster_name", "example", "alert_resource", "app/cert-a"),
		target: alert("severity", "warning", "k8s_cluster_name", "example", "alert_resource", "app/cert-a"),
	},
	{
		name:   "identity missing on the critical only",
		source: alert("severity", "critical", "k8s_cluster_name", "example"),
		target: alert("severity", "warning", "k8s_cluster_name", "example", "alert_family", "CertificateExpiry", "alert_resource", "app/cert-a"),
	},
	{
		name:   "cluster missing on both",
		source: alert("severity", "critical", "alert_family", "NodeMemoryPressure", "alert_resource", "node-a"),
		target: alert("severity", "warning", "alert_family", "NodeMemoryPressure", "alert_resource", "node-a"),
	},
	// #523: one crash-looping Deployment. The workload's critical and the
	// pod and Deployment warnings about it share WorkloadUnhealthy and
	// <namespace>/<kind>/<workload>, label sets as platform-alerts and the
	// vendored pack send them (tests/rules/platform-alerts/workload-identity).
	{
		name: "#523 the Deployment critical holds back a pod warning of the same workload",
		source: alert("alertname", "DeploymentNoAvailableReplicas", "severity", "critical", "k8s_cluster_name", "repro",
			"k8s_namespace_name", "team-a", "namespace", "team-a", "deployment", "web", "workload_kind", "Deployment", "workload", "web",
			"alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		target: alert("alertname", "KubePodCrashLooping", "severity", "warning", "k8s_cluster_name", "repro",
			"k8s_namespace_name", "team-a", "namespace", "team-a", "pod", "web-7f4d8c4c6f-wmq64", "container", "web",
			"workload_kind", "Deployment", "workload", "web", "alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		inhibits: true,
	},
	{
		name: "#523 the Deployment critical holds back its rollout warning",
		source: alert("alertname", "DeploymentNoAvailableReplicas", "severity", "critical", "k8s_cluster_name", "repro",
			"alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		target: alert("alertname", "KubeDeploymentReplicasMismatch", "severity", "warning", "k8s_cluster_name", "repro",
			"alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		inhibits: true,
	},
	{
		name: "#523 workload A's critical never holds back workload B's warning in the same namespace",
		source: alert("alertname", "DeploymentNoAvailableReplicas", "severity", "critical", "k8s_cluster_name", "repro",
			"k8s_namespace_name", "team-a", "alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		target: alert("alertname", "ContainerRestartingOften", "severity", "warning", "k8s_cluster_name", "repro",
			"k8s_namespace_name", "team-a", "alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/api"),
	},
	{
		name: "#523 a pod warning whose workload is unknown is never held back",
		source: alert("alertname", "DeploymentNoAvailableReplicas", "severity", "critical", "k8s_cluster_name", "repro",
			"k8s_namespace_name", "team-a", "alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		target: alert("alertname", "ContainerRestartingOften", "severity", "warning", "k8s_cluster_name", "repro",
			"k8s_namespace_name", "team-a", "pod", "web-7f4d8c4c6f-wmq64", "alert_family", "WorkloadUnhealthy"),
	},
	{
		name: "#523 the same workload name in another cluster",
		source: alert("severity", "critical", "k8s_cluster_name", "one",
			"alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
		target: alert("severity", "warning", "k8s_cluster_name", "two",
			"alert_family", "WorkloadUnhealthy", "alert_resource", "team-a/Deployment/web"),
	},
	{
		name:   "no labels but severity on either",
		source: alert("severity", "critical"),
		target: alert("severity", "warning"),
	},
}

func defaultInhibitGoldens(t *testing.T) []string {
	t.Helper()
	var out []string
	for _, chart := range []string{"observability-stack", "observability-alerting"} {
		gs, err := filepath.Glob("golden/" + chart + "/*.yaml")
		require.NoError(t, err)
		for _, g := range gs {
			base := filepath.Base(g)
			// The opt-in policy, and the unguarded escape hatch (whose
			// "cluster missing on both" verdict is the hatch's point).
			if base == "notifications-inhibit-namespace-wide.yaml" || base == "single-inhibit-unguarded.yaml" {
				continue
			}
			out = append(out, g)
		}
	}
	return out
}

// TestDefaultInhibitIsSameIncidentOnly: in every render of both charts
// but the opt-in ones, a critical never inhibits an unrelated warning and
// a missing identity label never widens inhibition. Where the built-in
// rule renders with its default scope, the same family and resource is
// inhibited. (A case that turns the rule off, or scopes it on labels of
// its own — `small-estate`'s `equal: [namespace]` — is held to the
// negatives only.)
func TestDefaultInhibitIsSameIncidentOnly(t *testing.T) {
	checked := map[string]int{}
	var positives int
	for _, g := range defaultInhibitGoldens(t) {
		rules, ok := renderedInhibitRules(t, g)
		if !ok {
			continue
		}
		defaultScope := false
		for _, r := range rules {
			if strings.Join(r.Equal, ",") == "alert_family,alert_resource,k8s_cluster_name" {
				defaultScope = true
			}
		}
		for _, c := range sameIncidentCases {
			if c.inhibits && !defaultScope {
				continue
			}
			assert.Equal(t, c.inhibits, inhibits(t, rules, c.source, c.target), "%s: %s", g, c.name)
		}
		if defaultScope {
			positives++
		}
		checked[strings.Split(g, "/")[1]]++
	}
	assert.NotZero(t, positives, "no golden renders the default same-incident rule")
	assert.NotZero(t, checked["observability-stack"], "no observability-stack golden renders an Alertmanager")
	assert.NotZero(t, checked["observability-alerting"], "no observability-alerting golden renders an Alertmanager")
}

// TestDefaultInhibitRuleShape: the same-incident rule as rendered, in a
// default render of each chart. The identity labels are guarded and in
// `equal`; k8s_namespace_name is no longer a key of the default.
func TestDefaultInhibitRuleShape(t *testing.T) {
	for _, g := range []string{
		"golden/observability-stack/single.yaml",
		"golden/observability-alerting/notifications-group-routes.yaml",
	} {
		rules, ok := renderedInhibitRules(t, g)
		require.True(t, ok, g)
		builtIn := rules[0]
		assert.Equal(t, []string{`severity = "critical"`, `alert_family =~ ".+"`, `alert_resource =~ ".+"`, `k8s_cluster_name =~ ".+"`},
			builtIn.SourceMatchers, g)
		assert.Equal(t, []string{`severity = "warning"`}, builtIn.TargetMatchers, g)
		assert.Equal(t, []string{"alert_family", "alert_resource", "k8s_cluster_name"}, builtIn.Equal, g)
		for _, r := range rules {
			if len(r.TargetMatchers) == 1 && r.TargetMatchers[0] == `severity = "warning"` {
				assert.Contains(t, r.Equal, "alert_resource", "%s: a built-in critical-over-warning rule without a resource identity", g)
			}
		}
	}
}

// TestUnguardedKeepsIdentityGuards: `requireLabels: false` drops the
// cluster guard only. An alert without a family or resource is still
// never part of a pair.
func TestUnguardedKeepsIdentityGuards(t *testing.T) {
	rules, ok := renderedInhibitRules(t, "golden/observability-stack/single-inhibit-unguarded.yaml")
	require.True(t, ok)
	for _, c := range sameIncidentCases {
		if c.name == "cluster missing on both" {
			// The hatch: same family and resource, no cluster label on
			// either, is now a pair.
			assert.True(t, inhibits(t, rules, c.source, c.target), c.name)
			continue
		}
		assert.Equal(t, c.inhibits, inhibits(t, rules, c.source, c.target), c.name)
	}
}

// TestNamespaceWideIsTheOptInBroadPolicy: `inhibit.namespaceWide.enabled`
// renders the broad rule after the same-incident one, in both charts. It
// silences an unrelated warning in the same namespace — that is the
// policy, and why it is off by default — and is still guarded: a missing
// namespace never widens it to the cluster.
func TestNamespaceWideIsTheOptInBroadPolicy(t *testing.T) {
	for _, chart := range []string{"observability-stack", "observability-alerting"} {
		g := "golden/" + chart + "/notifications-inhibit-namespace-wide.yaml"
		rules, ok := renderedInhibitRules(t, g)
		require.True(t, ok, g)
		require.Len(t, rules, 2, g)
		assert.Equal(t, []string{"k8s_cluster_name", "k8s_namespace_name"}, rules[1].Equal, g)

		unrelated := sameIncidentCases[0]
		assert.True(t, inhibits(t, rules, unrelated.source, unrelated.target), "%s: namespaceWide must inhibit across conditions", g)

		otherNS := alert("severity", "warning", "k8s_cluster_name", "example", "k8s_namespace_name", "other")
		assert.False(t, inhibits(t, rules, unrelated.source, otherNS), "%s: another namespace", g)

		noNS := alert("severity", "critical", "k8s_cluster_name", "example")
		noNSWarn := alert("severity", "warning", "k8s_cluster_name", "example", "certificate", "cert-b")
		assert.False(t, inhibits(t, rules, noNS, noNSWarn), "%s: namespace missing on both must not widen", g)
	}
}

// TestPlatformAlertsPairsShareIdentity: every alert family platform-alerts
// renders has its rules carry the same `alert_resource` template, so the
// two severities of one condition on one object are a pair and nothing
// else is.
func TestPlatformAlertsPairsShareIdentity(t *testing.T) {
	goldens, err := filepath.Glob("golden/platform-alerts/*.yaml")
	require.NoError(t, err)
	families := map[string]bool{}
	for _, g := range goldens {
		resource := map[string]string{}
		for _, d := range renderedDocs(t, g) {
			if d["kind"] != "VMRule" {
				continue
			}
			groups, _ := dig(d, "spec", "groups").([]any)
			for _, gr := range groups {
				rules, _ := gr.(map[string]any)["rules"].([]any)
				for _, r := range rules {
					labels, _ := r.(map[string]any)["labels"].(map[string]any)
					fam, _ := labels["alert_family"].(string)
					if fam == "" {
						continue
					}
					res, _ := labels["alert_resource"].(string)
					require.NotEmpty(t, res, "%s: family %s without alert_resource", g, fam)
					if prev, seen := resource[fam]; seen {
						assert.Equal(t, prev, res, "%s: family %s names its resource two ways", g, fam)
					}
					resource[fam] = res
					families[fam] = true
				}
			}
		}
	}
	for _, f := range []string{"NodeMemoryPressure", "EnvoyRoute5xxRatio", "EnvoyRouteP99Latency", "CertificateExpiry", "WorkloadUnhealthy"} {
		assert.True(t, families[f], "no golden renders the %s pair", f)
	}
}
