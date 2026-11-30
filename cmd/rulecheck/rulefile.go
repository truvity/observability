package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"go.yaml.in/yaml/v3"
)

// rulefileGroupKeys are the VMRule group fields a plain vmalert rule file
// also understands. Everything else a VMRule group may carry (tenant,
// headers, notifier headers ...) is operator-only and is dropped, so
// vmalert-tool does not refuse the file for a key it does not know.
var rulefileGroupKeys = map[string]bool{
	"name": true, "interval": true, "rules": true, "labels": true,
	"limit": true, "concurrency": true, "eval_offset": true, "eval_delay": true,
	"params": true, "type": true,
}

// runRulefile implements `rulecheck rulefile`: read rendered manifests (a
// `helm template` output, one or more files or stdin), and write every
// VMRule's `spec.groups` as ONE plain vmalert rule file on stdout — the
// input `vmalert-tool unittest` reads through `rule_files:`.
//
//	rulecheck rulefile [file ...] > rules.yaml
//
// LogsQL groups (`type: vlogs`) are skipped: vmalert-tool evaluates
// MetricsQL only. Two groups with the same name are refused, because
// vmalert refuses them too and a test would then run against whichever
// one it loaded.
func runRulefile(args []string, stdin io.Reader, stdout io.Writer) int {
	var inputs []io.Reader

	if len(args) == 0 {
		inputs = append(inputs, stdin)
	}

	for _, a := range args {
		f, err := os.Open(a) //nolint:gosec // a path the caller names on purpose
		if err != nil {
			return fail(err)
		}
		defer f.Close() //nolint:errcheck // read-only

		inputs = append(inputs, f)
	}

	groups := []any{}
	seen := map[string]bool{}

	for _, in := range inputs {
		dec := yaml.NewDecoder(in)

		for {
			var doc map[string]any

			err := dec.Decode(&doc)
			if errors.Is(err, io.EOF) {
				break
			}

			if err != nil {
				return fail(fmt.Errorf("rulefile: %w", err))
			}

			if doc == nil || doc["kind"] != "VMRule" {
				continue
			}

			spec, _ := doc["spec"].(map[string]any)
			gs, _ := spec["groups"].([]any)

			for _, g := range gs {
				gm, ok := g.(map[string]any)
				if !ok {
					continue
				}

				if t, _ := gm["type"].(string); t != "" && t != "prometheus" {
					continue
				}

				name, _ := gm["name"].(string)
				if seen[name] {
					return fail(fmt.Errorf("rulefile: two groups named %q", name))
				}

				seen[name] = true

				out := map[string]any{}

				for k, v := range gm {
					if rulefileGroupKeys[k] {
						out[k] = v
					}
				}

				groups = append(groups, out)
			}
		}
	}

	if len(groups) == 0 {
		return fail(errors.New("rulefile: no MetricsQL VMRule group in the input"))
	}

	var b strings.Builder

	enc := yaml.NewEncoder(&b)
	enc.SetIndent(2)

	if err := enc.Encode(map[string]any{"groups": groups}); err != nil {
		return fail(err)
	}

	if _, err := io.WriteString(stdout, b.String()); err != nil {
		return fail(err)
	}

	return 0
}
