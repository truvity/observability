{{/* The rendered VMRule object's name. */}}
{{- define "platform-alerts.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Every enabled group that needs `stores`, so one refusal can name them all.
*/}}
{{- define "platform-alerts.storeGroups" -}}
{{- $needing := list -}}
{{- if .Values.groups.writePath.enabled -}}{{- $needing = append $needing "writePath" -}}{{- end -}}
{{- if .Values.groups.storeLimits.enabled -}}{{- $needing = append $needing "storeLimits" -}}{{- end -}}
{{- join ", " $needing -}}
{{- end -}}

{{/*
A rule's labels: the estate's common labels with this rule's severity on
top, so `severity` can never be shadowed by a common label. An optional
`omit` names one common label to leave off (see `groups.pendingPods.
keepClusterLabel`).

An optional `family` and `resource` give a rule that is one severity of a
critical/warning pair its incident identity: `alert_family` (the same on
both rules of the pair) and `alert_resource` (a vmalert template naming
the affected object, rendered empty — so absent — when the object's labels
are missing). The Alertmanager's same-incident inhibit rule pairs a
critical with a warning only when both carry the same, non-empty values
(observability-alerting `notifications.inhibit`; docs/notifications.md,
"Inhibition"). Like `severity`, they sit on top of `commonLabels`.

An optional `ns` is a vmalert template naming the namespace of the object
the alert is about (see `platform-alerts.ns`); it is written to
`namespaceLabel` (default `k8s_namespace_name`), the label the
Alertmanager routes, groups and links on. A rule that aggregates keeps only
the labels of its `by (...)`, and a controller's own series carry the
controller's namespace, so the label is set from the object's namespace
here rather than trusted from the input. It renders empty, so absent, when
the object's namespace is unknown; empty `namespaceLabel` leaves it off.
*/}}
{{- define "platform-alerts.labels" -}}
{{- $severity := .severity -}}
{{- $common := deepCopy .root.Values.commonLabels -}}
{{- if .omit -}}{{- $_ := unset $common .omit -}}{{- end -}}
{{- $own := dict "severity" $severity -}}
{{- if and .ns .root.Values.namespaceLabel -}}
{{- $_ := set $own .root.Values.namespaceLabel .ns -}}
{{- end -}}
{{- if .family -}}
{{- if not .resource -}}{{- fail (printf "platform-alerts: internal: alert family %q has no resource identity" .family) -}}{{- end -}}
{{- $_ := set $own "alert_family" .family -}}
{{- $_ := set $own "alert_resource" .resource -}}
{{- end -}}
{{- $labels := merge $own $common -}}
{{- toYaml $labels -}}
{{- end -}}

{{/*
A rule's runbook link, or nothing when no base URL is configured. An
annotation with an empty value reads as a broken link, so it is omitted
rather than rendered blank.
*/}}
{{- define "platform-alerts.runbook" -}}
{{- if .root.Values.runbookBaseUrl -}}
runbook_url: {{ printf "%s/%s" (trimSuffix "/" .root.Values.runbookBaseUrl) .alert | quote }}
{{- end -}}
{{- end -}}

{{/*
The runbook link of a rule whose runbook is a section of one document (the
CloudNativePG runbooks, groups.cnpg.runbookUrl): <url>#<alert, lower-case>,
the anchor a Markdown heading of the alert's name gets. Called with (dict
"root" $ "url" <the document's URL> "alert" <name>); an empty url falls back
to platform-alerts.runbook.
*/}}
{{- define "platform-alerts.runbookAnchor" -}}
{{- if .url -}}
runbook_url: {{ printf "%s#%s" .url (lower .alert) | quote }}
{{- else -}}
{{- include "platform-alerts.runbook" (dict "root" .root "alert" .alert) -}}
{{- end -}}
{{- end -}}

{{/*
A selector with one more label matcher: `sel{m}` for a bare metric name,
`sel{..., m}` for a selector that already has matchers. Takes (dict "sel"
<selector> "m" <matcher>).
*/}}
{{- define "platform-alerts.withMatcher" -}}
{{- if hasSuffix "}" .sel -}}
{{- printf `%s, %s}` (trimSuffix "}" .sel) .m -}}
{{- else -}}
{{- printf `%s{%s}` .sel .m -}}
{{- end -}}
{{- end -}}

{{/*
A deadman for a series that must exist, per cluster.

A bare `absent(sel)` is true only when NO series matches, and a metrics
store can hold several clusters' series: the series vanishing from one
cluster leaves the others' behind, `absent()` stays false, and the outage is
silent. This renders, for a non-empty `clusterLabel` <c> and L = <c>, <by...>:

  (group by (L) (max_over_time(sel{c!=""}[<absentLookback>]))
     unless group by (L) (sel{c!=""}))
  or ((group by (L) (max_over_time(sel{c=""}[<absentLookback>]))
     unless ignoring (<c>) group by (L) (max_over_time(sel{c!=""}[<absentLookback>])))
     unless ignoring (<c>) group by (L) (sel))
  or (absent(sel) unless on() group(max_over_time(sel[<absentLookback>])))

Line 1, labelled: once per cluster (and per `by` label value) that HAD the
series within `absentLookback` and no longer does; its result carries those
labels, which the alert keeps (the rule omits the cluster label from its
static labels). The label is required on both sides, so an unlabelled series
never sits in the lookback side under a label set the current side cannot
match.

Line 2, unlabelled: a source that never carried the cluster label (an
external exporter, a single-cluster store) had the series within the lookback
and nothing reports it now, labelled or not. It fires per `by` value with no
cluster label. It is silenced where labelled history of the same `by` value
exists, because line 1 already answers for that: a source relabelled during a
migration leaves an unlabelled tail behind, and that tail must neither alert
while the labelled series is current nor alert a second time beside line 1
when it goes.

Line 3, whole store: `absent()` for "never existed / everything gone". It is
silenced by any history, which is now safe: every historical series is
covered by line 1 (labelled) or line 2 (unlabelled, or unlabelled beside
labelled, which line 1 covers). Before line 2 existed, unlabelled history
silenced this line while line 1 could never fire for it, a blind window of a
whole `absentLookback`.

One outage is one alert. Empty `clusterLabel` renders the bare `absent()`
byte for byte. `cur` is a suffix applied to the "now" side only (`== 1`);
`by` lists extra labels to keep per series.
*/}}
{{- define "platform-alerts.absentGuard" -}}
{{- $r := .root -}}
{{- $cur := default "" .cur -}}
{{- if $r.Values.clusterLabel -}}
{{- $cl := $r.Values.clusterLabel -}}
{{- $l := join ", " (concat (list $cl) (default (list) .by)) -}}
{{- $lb := $r.Values.absentLookback -}}
{{- $sc := include "platform-alerts.withMatcher" (dict "sel" .sel "m" (printf `%s!=""` $cl)) -}}
{{- $su := include "platform-alerts.withMatcher" (dict "sel" .sel "m" (printf `%s=""` $cl)) -}}
(group by ({{ $l }}) (max_over_time({{ $sc }}[{{ $lb }}])) unless group by ({{ $l }}) ({{ $sc }}{{ $cur }})) or ((group by ({{ $l }}) (max_over_time({{ $su }}[{{ $lb }}])) unless ignoring ({{ $cl }}) group by ({{ $l }}) (max_over_time({{ $sc }}[{{ $lb }}]))) unless ignoring ({{ $cl }}) group by ({{ $l }}) ({{ .sel }}{{ $cur }})) or (absent({{ .sel }}{{ $cur }}) unless on() group(max_over_time({{ .sel }}[{{ $lb }}])))
{{- else -}}
absent({{ .sel }}{{ $cur }})
{{- end -}}
{{- end -}}

{{/*
The annotation suffix naming the cluster a per-cluster absent alert is
about; empty for the whole-store alert, whose result has no cluster label.
*/}}
{{- define "platform-alerts.onCluster" -}}
{{- if .Values.clusterLabel -}}{{ printf "{{ with $labels.%s }} on cluster {{ . }}{{ end }}" .Values.clusterLabel }}{{- end -}}
{{- end -}}

{{/*
A restore-drill series (truvity/cnpg's `cnpg-restore-drill` exporter) with
`namespace` set to the SOURCE Cluster's namespace, whatever the scrape's
honor_labels mode. The exporter writes the source namespace into its own
`namespace` label. Scraped with honor_labels true (the drill chart's
PodMonitor asks for it) that label is kept; scraped with honor_labels false
(observability-emitters forces it agent-wide, `overrideHonorLabels`) the
target's namespace (the drill chart's own) overwrites it and the source one
survives as `exported_namespace`. `label_replace` with `(.+)` copies
`exported_namespace` over `namespace` only where it is non-empty, so both
modes key the joins and the text on the source Cluster. Takes the series
selector (or any vector expression) as its argument.
*/}}
{{- define "platform-alerts.cnpgDrillSource" -}}
label_replace({{ . }}, "namespace", "$1", "exported_namespace", "(.+)")
{{- end -}}

{{/*
The current `phase` of a CloudNativePG Cluster, for CNPGClusterNotReady's
text: a vmalert template that queries the Cluster's not-Ready condition
series when the annotation is rendered. The phase is NOT a label of that
alert (a label change is a new alert: the old one resolves and the new one
starts its `for` again), so the text reads it at render time; "unknown" when
the query returns nothing.
*/}}
{{- define "platform-alerts.cnpgCurrentPhase" -}}
{{- $cl := .Values.clusterLabel -}}
{{- if $cl -}}
{{ printf `{{ with query (printf "max by (phase) (cnpg_cluster_status_condition{type=\"Ready\", %s=\"%%s\", namespace=\"%%s\", cluster=\"%%s\"} == 0)" $labels.%s $labels.namespace $labels.cluster) }}{{ . | first | label "phase" }}{{ else }}unknown{{ end }}` $cl $cl }}
{{- else -}}
{{ `{{ with query (printf "max by (phase) (cnpg_cluster_status_condition{type=\"Ready\", namespace=\"%s\", cluster=\"%s\"} == 0)" $labels.namespace $labels.cluster) }}{{ . | first | label "phase" }}{{ else }}unknown{{ end }}` }}
{{- end -}}
{{- end -}}

{{/*
The rules of ONE probe group (`groups.probes`, or one entry of
`groups.probeGroups`): the alert, its deadman and, when `certExpiry` is on,
the certificate alert. Takes `root` (the chart's `$`), `g` (the group, every
key present) and `b` (the aggregation `by (...)` prefix, see vmrule.yaml).
Rendered at column 0; the caller indents it under `rules:`.
*/}}
{{- define "platform-alerts.probeRules" -}}
{{- $r := .root -}}
{{- $g := .g -}}
{{- $b := .b -}}
# An HTTP probe that is not answering 2xx from this cluster.
#
# `probe_success` is the blackbox exporter's own series for a probe
# of `observability-emitters` (`metrics.scrape.probes`): 1 while the
# URL answers as the module accepts (any 2xx by default), 0 for a
# refused connection, a TLS failure or any other status. `max by
# (probe)` so a probe that resolves to several targets is down only
# when all are.
- alert: {{ $g.alertName }}
  expr: >-
    max by ({{ $b }}probe) (probe_success{probe=~"{{ $g.probe }}"}) == 0
  for: {{ $g.for }}
  labels:
    {{- include "platform-alerts.labels" (dict "root" $r "severity" $g.severity) | nindent 4 }}
  annotations:
    {{- if $g.summary }}
    summary: {{ $g.summary | quote }}
    {{- else }}
    summary: "HTTP probe {{`{{ $labels.probe }}`}} has not answered 2xx for {{ $g.for }}"
    {{- end }}
    {{- if $g.description }}
    description: {{ $g.description | quote }}
    {{- else }}
    description: >-
      The probe {{`{{ $labels.probe }}`}} (charts/observability-emitters
      `metrics.scrape.probes`) has read probe_success == 0 for {{ $g.for }}: the URL
      refused the connection, failed TLS or answered something the
      probe's module does not accept (any 2xx, by default) from this
      cluster's own egress.
    {{- end }}
    {{- with (include "platform-alerts.runbook" (dict "root" $r "alert" $g.alertName)) }}{{ . | nindent 4 }}{{- end }}
# The deadman for the rule above.
#
# `probe_success == 0` evaluates to nothing, not to a value, when
# the series does not exist: a probe whose series never reached the
# store (the exporter down, the VMProbe not selected, the series
# filed under labels the store's readers do not see) makes
# {{ $g.alertName }} silent while the probe is not working at all.
# `absent()` is true exactly then. With the default selector it
# fires only when NO probe reports; name a probe (`probe`) to watch
# one, which is what a single-probe estate wants.
- alert: {{ $g.alertName }}Absent
  expr: >-
    {{ include "platform-alerts.absentGuard" (dict "root" $r "sel" (printf `probe_success{probe=~"%s"}` $g.probe) "by" (list "probe")) }}
  for: {{ $g.absentFor }}
  labels:
    {{- include "platform-alerts.labels" (dict "root" $r "severity" (default $g.severity $g.absentSeverity) "omit" $r.Values.clusterLabel) | nindent 4 }}
  annotations:
    summary: "No probe_success series for {{ $g.probe }} for {{ $g.absentFor }}{{ include "platform-alerts.onCluster" $r }}"
    description: >-
      probe_success{probe=~"{{ $g.probe }}"} has not been seen in
      {{ $g.absentFor }}{{ include "platform-alerts.onCluster" $r }}, so {{ $g.alertName }} cannot fire even if the
      URL is down. Check the blackbox exporter and the VMProbe
      (charts/observability-emitters `metrics.scrape.probes`), that the
      agent's scrape of the probe is up, and that its series carry the
      cluster's tenancy labels.
    {{- with (include "platform-alerts.runbook" (dict "root" $r "alert" (printf "%sAbsent" $g.alertName))) }}{{ . | nindent 4 }}{{- end }}
{{- if $g.certExpiry.enabled }}
# The TLS certificate a probe saw expires within `withinDays`.
# `probe_ssl_earliest_cert_expiry` is a Unix time and exists only
# for an https target; the earliest certificate of the chain.
- alert: {{ $g.certExpiry.alertName }}
  expr: >-
    min by ({{ $b }}probe) (probe_ssl_earliest_cert_expiry{probe=~"{{ $g.probe }}"}) - time() < {{ mul (int $g.certExpiry.withinDays) 86400 }}
  for: {{ $g.certExpiry.for }}
  labels:
    {{- include "platform-alerts.labels" (dict "root" $r "severity" $g.certExpiry.severity) | nindent 4 }}
  annotations:
    summary: "The TLS certificate seen by probe {{`{{ $labels.probe }}`}} expires within {{ $g.certExpiry.withinDays }} days"
    description: >-
      The earliest certificate in the chain the probe
      {{`{{ $labels.probe }}`}} (charts/observability-emitters
      `metrics.scrape.probes`) was shown expires in less than
      {{ $g.certExpiry.withinDays }} days.
    {{- with (include "platform-alerts.runbook" (dict "root" $r "alert" $g.certExpiry.alertName)) }}{{ . | nindent 4 }}{{- end }}
{{- end }}
{{- end -}}

{{/*
One `groups.probeGroups` entry with its defaults applied. A map of free keys
cannot carry defaults in values.yaml, so they are filled here. `alertName` and
`probe` have none and are required by the schema: a default name would make two
groups fire as one alert, a default selector would make a group read every probe
in the store.
*/}}
{{- define "platform-alerts.probeGroupDefaults" -}}
{{- $e := .entry -}}
{{- $cert := default (dict) $e.certExpiry -}}
{{- $g := dict "alertName" $e.alertName "probe" $e.probe "for" (default "5m" $e.for) "severity" (default "warning" $e.severity) "summary" (default "" $e.summary) "description" (default "" $e.description) "absentFor" (default "15m" $e.absentFor) "absentSeverity" (default "" $e.absentSeverity) -}}
{{- $_ := set $g "certExpiry" (dict "enabled" (default false $cert.enabled) "alertName" (default (printf "%sCertExpiring" $e.alertName) $cert.alertName) "withinDays" (default 14 $cert.withinDays) "for" (default "1h" $cert.for) "severity" (default "warning" $cert.severity)) -}}
{{- toJson $g -}}
{{- end -}}

{{/*
The vmalert label template that reads the namespace of the object an alert
is about, for `platform-alerts.labels`' `ns`. Takes (dict "from" <label>):
the label of the RESULT that holds the namespace — `namespace` for
kube-state-metrics, the kubelet and every source that reports the object's
own namespace; `exported_namespace` where the scrape's `namespace` (the
controller's) displaced it under `honor_labels: false` (cert-manager,
External Secrets, the ARC listener); `envoy_cluster_name` for an Envoy
Gateway route cluster (`<kind>route/<namespace>/<name>/rule/<n>`), whose
namespace is the route's — any other cluster name gives none.
*/}}
{{- define "platform-alerts.ns" -}}
{{- if eq .from "envoy_cluster_name" -}}
{{ `{{ if match "^[a-z]+route/[^/]+/.+$" $labels.envoy_cluster_name }}{{ reReplaceAll "^[a-z]+route/([^/]+)/.+$" "$1" $labels.envoy_cluster_name }}{{ end }}` }}
{{- else -}}
{{ printf "{{ $labels.%s }}" .from }}
{{- end -}}
{{- end -}}

{{/*
The workload incident identity (`alert_family` `WorkloadUnhealthy`): every
alert about one workload failing — its pods restarting, crash-looping, not
ready, OOM-killed, or the Deployment with too few or no replicas — names
the same `alert_resource`, `<namespace>/<workload_kind>/<workload>`, so the
Alertmanager's same-incident rule lets the critical
(`DeploymentNoAvailableReplicas`) hold back the warnings of THAT workload
and no other. The template renders empty, so the alert is never paired,
when any of the three is missing.
*/}}
{{- define "platform-alerts.workloadResource" -}}
{{ `{{ if and $labels.namespace $labels.workload_kind $labels.workload }}{{ $labels.namespace }}/{{ $labels.workload_kind }}/{{ $labels.workload }}{{ end }}` }}
{{- end -}}

{{/*
Pod -> workload, from kube-state-metrics: one series per (cluster,
namespace, pod) carrying `workload_kind` and `workload`, the pod's
controlling owner with a ReplicaSet resolved to ITS owner (a Deployment).
`kube_pod_owner` and `kube_replicaset_owner` are reduced per object first
(two kube-state-metrics replicas report each under their own `instance`)
and `topk by (...) (1, ...)` keeps one owner where an object lists several,
so neither join can fail on duplicate series. An owner of `<none>` (a bare
pod or ReplicaSet) gives no row. Takes (dict "c" <cluster prefix>).
*/}}
{{- define "platform-alerts.podWorkload" -}}
{{- $c := .c -}}
topk by ({{ $c }}namespace, pod) (1, max by ({{ $c }}namespace, pod, workload_kind, workload) (label_replace(label_replace(kube_pod_owner{owner_kind!~"ReplicaSet|<none>|", owner_name!~"<none>|"}, "workload_kind", "$1", "owner_kind", "(.+)"), "workload", "$1", "owner_name", "(.+)") or label_replace(label_replace(max by ({{ $c }}namespace, pod, replicaset) (label_replace(kube_pod_owner{owner_kind="ReplicaSet", owner_name!~"<none>|"}, "replicaset", "$1", "owner_name", "(.+)")) * on ({{ $c }}namespace, replicaset) group_left(owner_kind, owner_name) topk by ({{ $c }}namespace, replicaset) (1, max by ({{ $c }}namespace, replicaset, owner_kind, owner_name) (kube_replicaset_owner{owner_kind!~"<none>|", owner_name!~"<none>|"})), "workload_kind", "$1", "owner_kind", "(.+)"), "workload", "$1", "owner_name", "(.+)")))
{{- end -}}

{{/*
`expr` (a pod-level result: `namespace`, `pod`) with its workload's
`workload_kind` and `workload` added. A pod whose owner is unknown (its
kube_pod_owner dropped, an ephemeral namespace; a bare pod) keeps the
result as it was, without them: the `or on (...)` half. So the alert never
goes silent for want of an owner, and it is then simply not paired. Takes
(dict "c" <cluster prefix> "expr" <expression>).
*/}}
{{- define "platform-alerts.withPodWorkload" -}}
({{ .expr }}) * on ({{ .c }}namespace, pod) group_left(workload_kind, workload) {{ include "platform-alerts.podWorkload" (dict "c" .c) }} or on ({{ .c }}namespace, pod) ({{ .expr }})
{{- end -}}

{{/*
`expr` (a result naming an object of kind `kind` in the label `label`, e.g.
`Deployment` in `deployment`) with `workload_kind` and `workload` set from
it; a series without the label gets neither. Takes (dict "expr" "kind"
"label").
*/}}
{{- define "platform-alerts.withWorkload" -}}
label_replace(label_replace(({{ .expr }}), "workload_kind", "{{ .kind }}", "{{ .label }}", ".+"), "workload", "$1", "{{ .label }}", "(.+)")
{{- end -}}
