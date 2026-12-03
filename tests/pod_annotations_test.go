// `otlp.podAnnotations` and `cloudwatchLogs.podAnnotations`: annotations a
// consumer adds to the pod template of the gateway and of the CloudWatch
// reader. Both collectors read their CA file only at start, so a consumer
// that renders the CA Secret puts its checksum here and the pods roll with
// it. They merge with the chart's own config-checksum, and a key the chart
// owns is refused (tests/invalid/observability-emitters/pod-annotations-*).
package tests

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	podAnnotationsGolden = "golden/observability-emitters/pod-annotations.yaml"
	configChecksumKey    = "observability-emitters/config-checksum"
)

func podTemplateAnnotations(t *testing.T, suffix string) map[string]any {
	t.Helper()

	sts := findDoc(t, renderedDocs(t, podAnnotationsGolden), "StatefulSet", func(d map[string]any) bool {
		return strings.HasSuffix(dig(d, "metadata", "name").(string), suffix)
	})
	ann, ok := dig(sts, "spec", "template", "metadata", "annotations").(map[string]any)
	require.True(t, ok, "the %s pod template has annotations", suffix)

	return ann
}

func TestPodAnnotationsReachBothPodTemplates(t *testing.T) {
	for suffix, want := range map[string]map[string]string{
		"-gateway": {
			"example.private/ca-checksum": "0123456789abcdef",
			"example.private/numeric":     "12345",
		},
		"-cloudwatch": {
			"example.private/ca-checksum": "0123456789abcdef",
		},
	} {
		ann := podTemplateAnnotations(t, suffix)
		for k, v := range want {
			assert.Equal(t, v, ann[k], "%s annotation %s", suffix, k)
		}
		assert.Contains(t, ann, configChecksumKey, "%s keeps the chart's own annotation", suffix)
		assert.Len(t, ann, len(want)+1, "%s carries nothing else", suffix)
	}
}

func TestPodAnnotationsDefaultToOnlyTheChartsOwn(t *testing.T) {
	for _, d := range renderedDocs(t, "golden/observability-emitters/cloudwatch-audit.yaml") {
		if d["kind"] != "StatefulSet" {
			continue
		}
		name, _ := dig(d, "metadata", "name").(string)
		if !strings.HasSuffix(name, "-gateway") && !strings.HasSuffix(name, "-cloudwatch") {
			continue
		}
		ann, _ := dig(d, "spec", "template", "metadata", "annotations").(map[string]any)
		assert.Len(t, ann, 1, "%s: unset podAnnotations adds nothing", name)
		assert.Contains(t, ann, configChecksumKey, name)
	}
}
