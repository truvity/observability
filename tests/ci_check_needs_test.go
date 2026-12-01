package tests

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// The aggregate `check` job is the stable status for branch protection. It
// declares `needs:` and runs with `if: always()`, so it still runs when a
// dependency failed, was cancelled or was skipped. Listing a job in `needs`
// only orders it; the job's own steps must inspect each dependency's result,
// or a failed dependency can leave `check` green. Every job in `check.needs`
// must therefore appear as `needs.<job>.result` in one of check's steps.
func TestCheckJobInspectsEveryNeed(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", ".github", "workflows", "ci.yaml"))
	require.NoError(t, err)

	var wf struct {
		Jobs map[string]struct {
			Needs []string `yaml:"needs"`
			Steps []struct {
				Run string `yaml:"run"`
			} `yaml:"steps"`
		} `yaml:"jobs"`
	}
	require.NoError(t, yaml.Unmarshal(raw, &wf))

	check, ok := wf.Jobs["check"]
	require.True(t, ok, "ci.yaml has no `check` job")
	require.NotEmpty(t, check.Needs, "`check` declares no needs; this test would pass vacuously")

	var script strings.Builder
	for _, step := range check.Steps {
		script.WriteString(step.Run)
		script.WriteString("\n")
	}
	for _, need := range check.Needs {
		want := "needs." + need + ".result"
		require.Truef(t, strings.Contains(script.String(), want),
			"job `check` lists %q in needs but no step of `check` inspects %s; "+
				"add `- run: '[ \"${{ %s }}\" = \"success\" ]'` (or the exemption the job needs), "+
				"or the aggregate status ignores that dependency's failure", need, want, want)
	}
}
