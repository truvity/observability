package tests

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// haNames lists the rendered objects of one kind.
func haNames(docs []haDoc, kind string) []string {
	var out []string

	for _, d := range docs {
		if d.Kind == kind {
			out = append(out, d.Metadata.Name)
		}
	}

	return out
}

func haRender(t *testing.T, chart, values string, args ...string) []haDoc {
	t.Helper()

	out, stderr, err := helmTemplate(t, "x", chart, "observability",
		append([]string{"-f", "cases/" + chart + "/" + values + "/values.yaml"}, args...)...)
	require.NoErrorf(t, err, "%s", stderr)

	var docs []haDoc

	for _, raw := range strings.Split(out, "\n---\n") {
		var d haDoc
		require.NoError(t, yaml.Unmarshal([]byte(raw), &d))
		docs = append(docs, d)
	}

	return docs
}

// TestHAStoreLeftOutRunsOnce pins what a store outside `ha.stores` loses:
// the pair's budget and the divergence rule, and nothing else of the pair.
func TestHAStoreLeftOutRunsOnce(t *testing.T) {
	docs := haDocs(t, "golden/observability-stack/ha-traces-once.yaml")

	budgets := strings.Join(haNames(docs, "PodDisruptionBudget"), " ")
	assert.Contains(t, budgets, "metrics-pair")
	assert.Contains(t, budgets, "logs-pair")
	assert.NotContains(t, budgets, "traces-pair")

	assert.Len(t, haNames(docs, "VMAlert"), 4)
	assert.Len(t, haNames(docs, "StatefulSet"), 2, "the trace store still runs, once")

	out, stderr, err := helmTemplate(t, "x", "observability-stack", "observability",
		"-f", "cases/observability-stack/ha-traces-once/values.yaml")
	require.NoErrorf(t, err, "%s", stderr)
	assert.Contains(t, out, "LogStoreReplicaDivergence")
	assert.NotContains(t, out, "TraceStoreReplicaDivergence")
}

// TestHALogStoreRunsOnceHasNoPeerAlerter pins the logs half, in both charts
// that render the vmalerts: no twin pointed at an empty address.
func TestHALogStoreRunsOnceHasNoPeerAlerter(t *testing.T) {
	for chart, args := range map[string][]string{
		"observability-stack": {
			"--set-json", `ha.stores=["metrics","traces"]`,
			"--set", "ha.peer.logs=",
		},
		"observability-alerting": {
			"--set-json", `ha.stores=["metrics","traces"]`,
			"--set", "ha.peer.logs=",
		},
	} {
		values := "ha"
		if chart == "observability-stack" {
			// The `ha` case holds every store; give it the trace address
			// back and drop the log one.
			args = append(args, "--set", "ha.peer.traces=http://replica-vt-single-server.observability.svc:10428")
		}

		names := haNames(haRender(t, chart, values, args...), "VMAlert")
		require.Lenf(t, names, 3, "%s: %v", chart, names)

		joined := strings.Join(names, " ")
		assert.Contains(t, joined, "metrics-peer", chart)
		assert.NotContains(t, joined, "logs-peer", chart)
	}
}

// TestHAReplicaWithoutTheSingleStore renders the other half: the replica
// holds the paired stores alone.
func TestHAReplicaWithoutTheSingleStore(t *testing.T) {
	docs := haRender(t, "observability-stack", "replica",
		"--set-json", `ha.stores=["metrics","logs"]`,
		"--set", "victoria-traces-single.enabled=false")

	assert.Len(t, haNames(docs, "StatefulSet"), 1, "the log store")
	assert.Len(t, haNames(docs, "NetworkPolicy"), 2)
}

// TestHAProxyReadsASingleStoreFromThePrimaryAlone pins that the proxy, which
// takes the stack's `ha`, accepts `stores` and lists one backend for a store
// with no peer address.
func TestHAProxyReadsASingleStoreFromThePrimaryAlone(t *testing.T) {
	out, stderr, err := helmTemplate(t, "x", "observability-proxy", "observability",
		"-f", "cases/observability-proxy/ha/values.yaml",
		"--set-json", `ha.stores=["metrics","logs"]`,
		"--set", "ha.peer.traces=")
	require.NoErrorf(t, err, "%s", stderr)
	assert.Contains(t, out, "replica-victoria-logs-single-server")
	assert.NotContains(t, out, "replica-vt-single-server")
}
