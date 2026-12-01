// Every platform-alerts alert about a namespaced object carries the
// namespace label the Alertmanager routes, groups and links on (#522).
//
// A rule that aggregates keeps only the labels of its `by (...)`, so
// before #522 every aggregating rule dropped `k8s_namespace_name`: a route
// matching it, the default group_by and the notification links never saw
// the namespace. The rules now set it from the object's namespace. This
// test holds every rendered alert whose text names a namespace
// (`$labels.namespace` or `$labels.exported_namespace` in its summary or
// description) to carrying the label, so a new rule cannot reintroduce
// the gap. Behaviour (the value is the OBJECT's namespace) is proved by
// tests/rules/platform-alerts/namespace-label.
package tests

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPlatformAlertsNamespacedAlertsCarryNamespaceLabel(t *testing.T) {
	goldens, err := filepath.Glob("golden/platform-alerts/*.yaml")
	require.NoError(t, err)
	checked := 0
	for _, g := range goldens {
		for _, d := range renderedDocs(t, g) {
			if d["kind"] != "VMRule" {
				continue
			}
			groups, _ := dig(d, "spec", "groups").([]any)
			for _, gr := range groups {
				rules, _ := gr.(map[string]any)["rules"].([]any)
				for _, r := range rules {
					rule := r.(map[string]any)
					name, _ := rule["alert"].(string)
					if name == "" {
						continue
					}
					ann, _ := rule["annotations"].(map[string]any)
					text := ""
					for _, k := range []string{"summary", "description"} {
						s, _ := ann[k].(string)
						text += s
					}
					if !strings.Contains(text, "$labels.namespace") && !strings.Contains(text, "$labels.exported_namespace") {
						continue
					}
					labels, _ := rule["labels"].(map[string]any)
					expr, _ := rule["expr"].(string)
					_, labelled := labels["k8s_namespace_name"]
					kept := strings.Contains(expr, "k8s_namespace_name, ")
					assert.True(t, labelled || kept, "%s: %s names a namespace but sets no k8s_namespace_name and keeps none in its by (...)", g, name)
					checked++
				}
			}
		}
	}
	assert.NotZero(t, checked)
}
