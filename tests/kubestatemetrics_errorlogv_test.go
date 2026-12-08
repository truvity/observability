// kube-state-metrics logs an ERROR ("got nil while resolving path") for every
// object whose `status` is not written yet, for each metric whose path runs
// through `status`. The presets quiet those lines with `errorLogV`, which
// moves the line to a klog verbosity the chart never turns on, and never
// with `nilIsZero`: a CloudNativePG Cluster without `status.readyInstances`
// must keep exporting no `cnpg_cluster_ready_instances` series, not a 0 the
// replica alert would read as "no replica ready". This pins both halves.
package tests

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

func TestStatusMetricsQuietMissingStatusAndNeverNilIsZero(t *testing.T) {
	// golden -> the metrics that read `status` in that preset.
	want := map[string][]string{
		"golden/observability-emitters/kargo-preset.yaml":      {"kargo_stage_condition", "kargo_promotion_phase"},
		"golden/observability-emitters/nodeclaims-preset.yaml": {"nodeclaim_status_condition"},
		"golden/observability-emitters/cnpg-preset.yaml":       {"cnpg_cluster_status_condition", "cnpg_cluster_ready_instances"},
	}
	for golden, names := range want {
		var cfg string
		for _, doc := range splitDocs(t, golden) {
			var o struct {
				Kind     string `yaml:"kind"`
				Metadata struct {
					Name string `yaml:"name"`
				} `yaml:"metadata"`
				Data map[string]string `yaml:"data"`
			}
			if yaml.Unmarshal(doc, &o) == nil && o.Kind == "ConfigMap" && strings.HasSuffix(o.Metadata.Name, "-customresourcestate-config") {
				cfg = o.Data["config.yaml"]
			}
		}
		require.NotEmpty(t, cfg, "%s: no customresourcestate ConfigMap", golden)

		var c struct {
			Spec struct {
				Resources []struct {
					Metrics []struct {
						Name      string `yaml:"name"`
						ErrorLogV int    `yaml:"errorLogV"`
						Each      struct {
							Gauge struct {
								Path      []string `yaml:"path"`
								NilIsZero bool     `yaml:"nilIsZero"`
							} `yaml:"gauge"`
							StateSet struct {
								Path []string `yaml:"path"`
							} `yaml:"stateSet"`
						} `yaml:"each"`
					} `yaml:"metrics"`
				} `yaml:"resources"`
			} `yaml:"spec"`
		}
		require.NoError(t, yaml.Unmarshal([]byte(cfg), &c))

		seen := map[string]bool{}
		for _, r := range c.Spec.Resources {
			for _, m := range r.Metrics {
				assert.False(t, m.Each.Gauge.NilIsZero, "%s: %s must not set nilIsZero (a missing value would export 0)", golden, m.Name)
				for _, n := range names {
					if m.Name != n {
						continue
					}
					seen[n] = true
					assert.Positive(t, m.ErrorLogV, "%s: %s reads status and needs errorLogV so a not-yet-written status logs no ERROR line", golden, n)
				}
			}
		}
		for _, n := range names {
			assert.True(t, seen[n], "%s: metric %s not rendered", golden, n)
		}
	}
}
