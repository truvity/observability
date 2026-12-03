// A collector reads `tls.ca_file` once, at start, so a CA Secret that is
// rotated is on disk but not in the process, and every send then fails with
// "certificate signed by unknown authority" until a person restarts the pod.
// `tls.reload_interval` does not reload a client's CA, and a pod-template
// checksum cannot see a Secret's content, so a pod that mounts a destination
// CA carries a watcher container that restarts the collector when the mounted
// CA changes (templates/_helpers.tpl, "Picking up a CA that changed on disk").
//
// Config-shape tests over the golden renders. The watcher's shell was also run
// by hand against a stand-in process: a changed file made it send SIGTERM to
// that process once, and an unchanged one made it do nothing.
package tests

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	caReloadGateway    = "golden/observability-emitters/remote-tls-destination.yaml"
	caReloadCloudwatch = "golden/observability-emitters/cloudwatch-audit.yaml"
	caReloadOff        = "golden/observability-emitters/ca-reload-off.yaml"
	caReloadNoCA       = "golden/observability-emitters/minimal.yaml"
)

func caReloadContainers(docs []map[string]any) (watchers int, shared int) {
	for _, d := range docs {
		if d["kind"] != "StatefulSet" {
			continue
		}
		if dig(d, "spec", "template", "spec", "shareProcessNamespace") == true {
			shared++
		}
		cs, _ := dig(d, "spec", "template", "spec", "containers").([]any)
		for _, c := range cs {
			if m, ok := c.(map[string]any); ok && m["name"] == "ca-reload" {
				watchers++
			}
		}
	}

	return watchers, shared
}

// withoutCAReload drops the watcher from a container list, for a test of the
// containers a workload has of its own.
func withoutCAReload(containers []any) []any {
	var out []any

	for _, c := range containers {
		if m, ok := c.(map[string]any); ok && m["name"] == "ca-reload" {
			continue
		}

		out = append(out, c)
	}

	return out
}

func statefulSetNamed(t *testing.T, docs []map[string]any, suffix string) map[string]any {
	t.Helper()

	return findDoc(t, docs, "StatefulSet", func(d map[string]any) bool {
		return strings.HasSuffix(dig(d, "metadata", "name").(string), suffix)
	})
}

func containerNamed(t *testing.T, sts map[string]any, name string) map[string]any {
	t.Helper()

	cs, _ := dig(sts, "spec", "template", "spec", "containers").([]any)
	for _, c := range cs {
		if m, ok := c.(map[string]any); ok && m["name"] == name {
			return m
		}
	}
	require.Failf(t, "no such container", "%q in %v", name, dig(sts, "metadata", "name"))

	return nil
}

func mountNames(c map[string]any) []string {
	var out []string

	ms, _ := c["volumeMounts"].([]any)
	for _, m := range ms {
		if mm, ok := m.(map[string]any); ok {
			out = append(out, mm["name"].(string))
		}
	}

	return out
}

func caMountNames(c map[string]any) []string {
	var out []string

	for _, n := range mountNames(c) {
		if strings.HasPrefix(n, "ca-") {
			out = append(out, n)
		}
	}

	return out
}

func TestCAReloadWatcherIsRenderedBesideTheGateway(t *testing.T) {
	sts := statefulSetNamed(t, renderedDocs(t, caReloadGateway), "-gateway")

	assert.Equal(t, true, dig(sts, "spec", "template", "spec", "shareProcessNamespace"),
		"the watcher signals the collector's process, so the pod shares one PID namespace")

	collector := containerNamed(t, sts, "collector")
	watcher := containerNamed(t, sts, "ca-reload")

	// It watches exactly the CA volumes the collector verifies with, no more
	// and no fewer, and nothing it could write to.
	require.NotEmpty(t, caMountNames(collector))
	assert.Equal(t, caMountNames(collector), mountNames(watcher))
	assert.Equal(t, true, dig(watcher, "securityContext", "readOnlyRootFilesystem"))
	assert.Equal(t, false, dig(watcher, "securityContext", "allowPrivilegeEscalation"))
}

func TestCAReloadWatcherIsRenderedBesideTheCloudwatchReader(t *testing.T) {
	sts := statefulSetNamed(t, renderedDocs(t, caReloadCloudwatch), "-cloudwatch")

	assert.Equal(t, true, dig(sts, "spec", "template", "spec", "shareProcessNamespace"))

	collector := containerNamed(t, sts, "collector")
	watcher := containerNamed(t, sts, "ca-reload")

	require.NotEmpty(t, caMountNames(collector))
	assert.Equal(t, caMountNames(collector), mountNames(watcher))
}

func TestCAReloadWatcherSignalsTheCollectorAndNothingElse(t *testing.T) {
	sts := statefulSetNamed(t, renderedDocs(t, caReloadGateway), "-gateway")
	script := strings.Join(stringList(t, dig(containerNamed(t, sts, "ca-reload"), "command")), "\n")

	assert.Contains(t, script, "/etc/observability-emitters/ca/*/ca.crt", "it hashes the files the exporters read")
	assert.Contains(t, script, "pidof otelcol-contrib")
	assert.Contains(t, script, "kill -TERM", "a graceful stop: the collector drains its queue and the kubelet restarts the container")
	assert.NotContains(t, script, "kill -9")
	assert.NotContains(t, script, "kill -KILL")
}

func TestCAReloadWatcherIsAbsentWithoutACAOrWhenTurnedOff(t *testing.T) {
	for _, path := range []string{caReloadNoCA, caReloadOff} {
		watchers, shared := caReloadContainers(renderedDocs(t, path))
		assert.Zero(t, watchers, path)
		assert.Zero(t, shared, path)
	}
}
