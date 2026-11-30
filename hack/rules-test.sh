#!/usr/bin/env bash
# hack/rules-test.sh [CASE_DIR ...]
#
# Behavioural rule tests: evaluate the RENDERED alert rules against
# synthetic failure time series with vmalert-tool, instead of only parsing
# and linting them. See tests/rules/README.md for the contract.
#
# For every tests/rules/<chart>/<case>/ (or only the case directories
# given as arguments):
#   1. copy the case directory into a temp directory;
#   2. `helm template <chart> charts/<chart> -f values.yaml` (release name =
#      chart name, the same as the goldens; namespace from an optional
#      `namespace` file, else `default`);
#   3. write every VMRule's MetricsQL `spec.groups` into `rules.yaml` there
#      (`rulecheck rulefile`, cmd/rulecheck/rulefile.go);
#   4. run `vmalert-tool unittest --files <f>` on each `*_test.yaml`, from
#      the temp directory, so `rule_files: [rules.yaml]` resolves to it.
# Any render error, empty rule file or failed test fails the script.
set -euo pipefail

root="$(cd "$(dirname "$0")/.." && pwd)"

if ! command -v vmalert-tool >/dev/null 2>&1; then
  echo "rules-test: vmalert-tool not found — it ships with devbox.json's victoriametrics package (run inside 'devbox shell')" >&2
  exit 2
fi

work="$(mktemp -d)"
trap 'rm -rf "$work"' EXIT

# One build of the extractor, not one `go run` per case.
(cd "$root" && go build -o "$work/rulecheck" ./cmd/rulecheck)

cases=("$@")
if [ ${#cases[@]} -eq 0 ]; then
  shopt -s nullglob
  cases=("$root"/tests/rules/*/*/)
  shopt -u nullglob
fi
if [ ${#cases[@]} -eq 0 ]; then
  echo "rules-test: no case under tests/rules/<chart>/<case>/" >&2
  exit 1
fi

fail=0
ran=0
for case_dir in "${cases[@]}"; do
  case_dir="$(cd "$case_dir" && pwd)"
  case_name="$(basename "$case_dir")"
  chart="$(basename "$(dirname "$case_dir")")"
  label="$chart/$case_name"

  if [ ! -d "$root/charts/$chart" ]; then
    echo "FAIL $label: no chart charts/$chart" >&2
    fail=1
    continue
  fi
  if [ ! -f "$case_dir/values.yaml" ]; then
    echo "FAIL $label: no values.yaml" >&2
    fail=1
    continue
  fi

  shopt -s nullglob
  tests=("$case_dir"/*_test.yaml)
  shopt -u nullglob
  if [ ${#tests[@]} -eq 0 ]; then
    echo "FAIL $label: no *_test.yaml" >&2
    fail=1
    continue
  fi

  tmp="$work/$chart/$case_name"
  mkdir -p "$tmp"
  cp -R "$case_dir"/. "$tmp"/

  if ! helm template "$chart" "$root/charts/$chart" \
        --namespace "$(cat "$case_dir/namespace" 2>/dev/null || echo default)" \
        -f "$case_dir/values.yaml" > "$tmp/rendered.yaml"; then
    echo "FAIL $label: helm template failed" >&2
    fail=1
    continue
  fi
  if ! "$work/rulecheck" rulefile "$tmp/rendered.yaml" > "$tmp/rules.yaml"; then
    echo "FAIL $label: could not extract the VMRule groups" >&2
    fail=1
    continue
  fi

  for t in "${tests[@]}"; do
    f="$(basename "$t")"
    if (cd "$tmp" && vmalert-tool unittest --files "$f") > "$tmp/$f.log" 2>&1; then
      echo "ok   $label/$f"
    else
      echo "FAIL $label/$f" >&2
      # vmalert-tool logs its in-process storage start-up too; the test
      # verdict is what matters, so print the log in full on failure only.
      cat "$tmp/$f.log" >&2
      fail=1
    fi
    ran=$((ran + 1))
  done
done

if [ "$fail" = 0 ]; then
  echo "rules-test: $ran test file(s) passed"
fi
exit $fail
