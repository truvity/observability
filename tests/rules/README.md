# Behavioural rule tests

Lint, the golden renders and `just rulecheck` prove that an alert rule
renders, parses and has the right shape. None of them evaluates it, so a
rule that never selects a series (a missing input), or that fails at
evaluation time (a join with duplicate series), passed every check. The
tests here evaluate the RENDERED rules against synthetic time series with
`vmalert-tool unittest`, so a rule is proved to fire on the failure it is
for and to stay quiet on the healthy case.

Run them with `just rules-test` (all cases) or
`just rules-test tests/rules/<chart>/<case>` (some). `just test`, and so
CI, runs all of them. `vmalert-tool` comes from devbox.json's
`victoriametrics` package, pinned to the VictoriaMetrics version
charts/observability-stack runs.

## The contract

One directory per case:

```
tests/rules/<chart>/<case>/
  values.yaml        chart values for this case (required)
  *_test.yaml        one or more vmalert-tool unittest files (at least one)
  namespace          optional: the release namespace, default `default`
```

For every case, `hack/rules-test.sh`:

1. copies the case directory into a temporary directory;
2. renders `helm template <chart> charts/<chart> -f values.yaml` (the
   release name is the chart name, the same as the golden renders, so
   object names such as the stack's backup CronJobs are
   `observability-stack-backup-…`);
3. writes every VMRule's `spec.groups` into a plain vmalert rule file
   `rules.yaml` in that temporary directory (`rulecheck rulefile`,
   cmd/rulecheck/rulefile.go). LogsQL groups (`type: vlogs`) are left out:
   vmalert-tool evaluates MetricsQL only;
4. runs `vmalert-tool unittest --files <file>` on each `*_test.yaml`, from
   the temporary directory.

Any render error, an empty rule file or a failed test fails the recipe.

So each test file names the rendered rules as:

```yaml
rule_files:
  - rules.yaml
```

## Writing a test

- vmalert-tool starts every test at `946684800` (2000-01-01T00:00:00Z):
  a timestamp-valued series (`kube_cronjob_created`, a last-success time)
  must be written as an absolute value relative to that, e.g. `946500000`
  is about 51 hours before the first sample.
- `alert_rule_test` needs `groupname` (the rendered group name, e.g.
  `platform-alerts.backups`); the tool adds an `alertgroup` label to
  every alert. It compares `exp_annotations` too, so give the rendered
  `summary` and `description`, with `$labels` substituted.
- Only FIRING alerts are compared: a rule with `for: 30m` is not in
  `exp_alerts` at `eval_time: 20m`.
- Write the reproducer of the issue a case is for, with the CORRECT
  expectation, and name the issue in the test's `name`; add the healthy
  case beside every firing one.
- Two kube-state-metrics replicas report the same object under different
  `instance` labels; a case that joins on kube-state-metrics series
  should include them.
