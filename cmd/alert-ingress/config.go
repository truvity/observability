// Package main is the alert-ingress binary: it knows the envelope a cloud
// notification service wraps a message in, and Alertmanager's own
// POST /api/v2/alerts. See docs/alert-ingress.md for the contract this
// file and its neighbours implement.
package main

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"
)

// Duration parses as a Go duration string ("15m", "1h") rather than as
// yaml.v3's own default numeric decoding of time.Duration, which would
// read `interval: 15m` as a parse error rather than fifteen minutes: the
// standard library type has no YAML mapping of its own, and guessing one
// silently is how a chart value renders and then means nothing at all.
type Duration time.Duration

// UnmarshalYAML implements yaml.Unmarshaler.
func (d *Duration) UnmarshalYAML(node *yaml.Node) error {
	var s string
	if err := node.Decode(&s); err != nil {
		return fmt.Errorf("duration: %w", err)
	}

	parsed, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("duration %q: %w", s, err)
	}

	*d = Duration(parsed)

	return nil
}

// AlertSpec is one mapping's rendered alert: `alertname` and `severity`
// are their own fields rather than living inside `labels`, so that
// nothing a mapping writes under `labels.severity` can shadow the field
// the routing tree actually keys on — the same rule
// platform-alerts.labels enforces for its own commonLabels.
type AlertSpec struct {
	Alertname   string            `yaml:"alertname"`
	Severity    string            `yaml:"severity"`
	Labels      map[string]string `yaml:"labels"`
	Annotations map[string]string `yaml:"annotations"`
	// Resolved is an optional template. When it renders to "true" the
	// alert is posted already ended (`endsAt` = now), which is how a
	// source that DOES say a state stopped being true (a CloudWatch alarm
	// going back to OK) clears the alert it raised. Empty or any other
	// value is today's behaviour: a firing alert. The labels must not
	// depend on the state, or the resolve names a different alert.
	Resolved string `yaml:"resolved"`
	// EventTime is an optional template naming when the event happened
	// (CloudWatch: `{{ .StateChangeTime }}`). A mapping that sets it, or
	// sets Resolved, is a stateful source: its alerts take their startsAt
	// from the event time, and a transition older than the newest one
	// already applied for the same alert is dropped (see ordering.go). A
	// value that is empty or not a timestamp falls back to the SNS
	// Timestamp, then to now.
	EventTime string `yaml:"eventTime"`
}

// Mapping is one entry of `mappings`, tried in the order they are
// declared; the first whose Match holds is applied and the rest are never
// consulted.
type Mapping struct {
	Name  string            `yaml:"name"`
	Match map[string]string `yaml:"match"`
	// MatchRegex is a set of RE2 patterns, each searched (unanchored) in
	// the text at a path. It is how a plain-text message is matched: use
	// `_sns.Message` or `_sns.Subject`. Every pattern here AND every
	// equality in Match must hold.
	MatchRegex map[string]string `yaml:"matchRegex"`
	Alert      AlertSpec         `yaml:"alert"`
	// ResolveAfter overrides Config.ResolveAfter for the alerts this
	// mapping posts; zero means the global value. A source that sends a
	// state change once and then stays silent for as long as the state
	// holds (a CloudWatch alarm in ALARM) needs a longer expiry than a
	// one-shot event, with the resolve as the normal way out.
	ResolveAfter Duration `yaml:"resolveAfter"`
}

// The input modes.
const (
	ModeHTTP = "http"
	ModeSQS  = "sqs"
	ModeBoth = "both"
)

// Input is `input`: which of the two ways in this process listens on.
type Input struct {
	Mode string    `yaml:"mode"`
	SQS  SQSConfig `yaml:"sqs"`
}

// HTTP reports whether the webhook accepts deliveries.
func (i Input) HTTP() bool { return i.Mode != ModeSQS }

// UsesSQS reports whether the queue is polled.
func (i Input) UsesSQS() bool { return i.Mode == ModeSQS || i.Mode == ModeBoth }

// SQSConfig is `input.sqs`. Credentials are never configured here: the
// default AWS SDK chain (pod identity, IRSA) is the only source.
type SQSConfig struct {
	QueueURL string `yaml:"queueURL"`
	// Region is derived from QueueURL when empty.
	Region          string `yaml:"region"`
	WaitTimeSeconds int    `yaml:"waitTimeSeconds"`
	MaxMessages     int    `yaml:"maxMessages"`
	// VisibilityTimeoutSeconds is sent on every receive, so it, not the
	// queue's own setting, is what hides a received message. Default 300,
	// the same as the Pulumi queue package. A message still being processed
	// is extended by this much, every half of it.
	VisibilityTimeoutSeconds int `yaml:"visibilityTimeoutSeconds"`
	Concurrency              int `yaml:"concurrency"`
	// ConfirmSubscriptions makes a signed, allow-listed
	// SubscriptionConfirmation found in the queue be confirmed (through the
	// same Verifier.Confirm the webhook uses). Nil means true.
	ConfirmSubscriptions *bool `yaml:"confirmSubscriptions"`
}

// Confirms reports whether queue confirmations are followed (default true).
func (q SQSConfig) Confirms() bool { return q.ConfirmSubscriptions == nil || *q.ConfirmSubscriptions }

// validate applies the defaults and refuses what cannot work.
func (i *Input) validate() error {
	switch i.Mode {
	case "":
		i.Mode = ModeHTTP
	case ModeHTTP, ModeSQS, ModeBoth:
	default:
		return fmt.Errorf("input.mode %q is not one of http, sqs, both", i.Mode)
	}

	if !i.UsesSQS() {
		return nil
	}

	q := &i.SQS
	if q.QueueURL == "" {
		return fmt.Errorf("input.sqs.queueURL is empty: input.mode %q has no queue to poll", i.Mode)
	}

	if q.Region == "" {
		q.Region = regionFromQueueURL(q.QueueURL)
		if q.Region == "" {
			return fmt.Errorf("input.sqs.region is empty and cannot be derived from queueURL %q", q.QueueURL)
		}
	}

	if q.WaitTimeSeconds == 0 {
		q.WaitTimeSeconds = 20
	}

	if q.MaxMessages == 0 {
		q.MaxMessages = 10
	}

	if q.VisibilityTimeoutSeconds == 0 {
		q.VisibilityTimeoutSeconds = 300
	}

	if q.Concurrency == 0 {
		q.Concurrency = 1
	}

	switch {
	case q.WaitTimeSeconds < 0 || q.WaitTimeSeconds > 20:
		return fmt.Errorf("input.sqs.waitTimeSeconds %d is outside 0..20", q.WaitTimeSeconds)
	case q.MaxMessages < 1 || q.MaxMessages > 10:
		return fmt.Errorf("input.sqs.maxMessages %d is outside 1..10", q.MaxMessages)
	case q.VisibilityTimeoutSeconds < 0 || q.VisibilityTimeoutSeconds > 43200:
		return fmt.Errorf("input.sqs.visibilityTimeoutSeconds %d is outside 0..43200", q.VisibilityTimeoutSeconds)
	case q.Concurrency < 1:
		return fmt.Errorf("input.sqs.concurrency %d is below 1", q.Concurrency)
	}

	return nil
}

// regionFromQueueURL reads the region out of an SQS queue URL of the form
// https://sqs.<region>.amazonaws.com/<account>/<name> (or the .com.cn
// partition), and returns "" for anything else.
func regionFromQueueURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}

	parts := strings.Split(u.Hostname(), ".")
	if len(parts) >= 4 && parts[0] == "sqs" && parts[2] == "amazonaws" {
		return parts[1]
	}

	return ""
}

// Heartbeat recognises the estate's own scheduled proof-of-life message.
// It carries no `alert:` field, on purpose: a heartbeat is COUNTED, never
// posted to Alertmanager. Its only job is to keep
// alert_ingress_messages_total{mapping="heartbeat"} moving for the
// chart's own VMRule to watch — posting it as a real alert every interval
// would page somebody for a message that means nothing went wrong.
type Heartbeat struct {
	Match    map[string]string `yaml:"match"`
	Interval Duration          `yaml:"interval"`
}

// Unmapped shapes the CloudEventUnmapped alert, so that the tree can route
// it. Labels are static strings, never templates: the unmapped path exists
// for bodies this service does not understand, and it must stay free of
// the template step. An absent block is today's behaviour: severity
// warning and no label beyond alertname.
type Unmapped struct {
	Severity string            `yaml:"severity"`
	Labels   map[string]string `yaml:"labels"`
}

// promLabelName is a Prometheus label name, the shape Alertmanager accepts.
var promLabelName = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

// Unmapped shapes the CloudEventUnmapped alert so the routing tree can
// route it. Labels are static strings, never templates: the unmapped path
// Config is exactly what the chart renders into the mounted ConfigMap.
// Nothing here names an estate: every particular is a value this file was
// handed.
type Config struct {
	Alertmanager struct {
		URL string `yaml:"url"`
	} `yaml:"alertmanager"`
	// Topics this receiver will confirm a subscription from and accept a
	// notification for. Required and refused empty: an endpoint that
	// confirms anything can be subscribed to anyone's topic and fed
	// alerts.
	Topics    []string  `yaml:"topics"`
	Mappings  []Mapping `yaml:"mappings"`
	Heartbeat Heartbeat `yaml:"heartbeat"`
	Unmapped  Unmapped  `yaml:"unmapped"`
	// ResolveAfter is how long after `startsAt` an alert's `endsAt` is
	// set. Cloud events do not resolve themselves — nothing tells this
	// service a GuardDuty finding stopped being true — so the alert
	// expires on a timer rather than lingering in Alertmanager forever.
	ResolveAfter Duration `yaml:"resolveAfter"`
	// Input chooses where messages come from. Absent, it is http: today's
	// behaviour.
	Input Input `yaml:"input"`
}

// LoadConfig reads and validates the configuration the chart mounted.
// ResolveAfter defaults to one hour when the file omits it, mirroring the
// chart's own schema default; every other value is required.
func LoadConfig(path string) (Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return Config{}, fmt.Errorf("reading config %s: %w", path, err)
	}

	cfg := Config{ResolveAfter: Duration(time.Hour)}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return Config{}, fmt.Errorf("parsing config %s: %w", path, err)
	}

	if err := cfg.Validate(); err != nil {
		return Config{}, fmt.Errorf("config %s: %w", path, err)
	}

	return cfg, nil
}

// Validate re-states, in the binary, the refusals the chart already makes
// at render time. The chart is the only thing a consumer is meant to
// edit, but this process reads a ConfigMap rather than the values file
// itself, and trusting whatever is mounted — a hand edit, a release
// rolled back to a ConfigMap an older chart version wrote — would be the
// same mistake Config.RenderClaim in pkg/tenancy refuses to make: a
// validated shape three steps upstream is not evidence about the bytes on
// disk right now.
func (c *Config) Validate() error {
	if c.Alertmanager.URL == "" {
		return fmt.Errorf("alertmanager.url is empty: there is nowhere to POST an alert")
	}

	if len(c.Topics) == 0 {
		return fmt.Errorf("topics is empty: an endpoint that confirms and accepts any topic can be subscribed to anyone's topic and fed alerts")
	}

	if len(c.Heartbeat.Match) == 0 {
		return fmt.Errorf("heartbeat.match is empty: the path this service sits on could die and nothing on the estate's side would be told")
	}

	for i, m := range c.Mappings {
		for path, pattern := range m.MatchRegex {
			if _, err := regexp.Compile(pattern); err != nil {
				return fmt.Errorf("mappings[%d] (%s) matchRegex %q: %w", i, m.Name, path, err)
			}
		}

		if m.Alert.Alertname == "" {
			return fmt.Errorf("mappings[%d] (%s) has no alert.alertname", i, m.Name)
		}

		if m.ResolveAfter < 0 {
			return fmt.Errorf("mappings[%d] (%s) has a negative resolveAfter", i, m.Name)
		}

		if m.Alert.Severity == "" {
			return fmt.Errorf("mappings[%d] (%s) has no alert.severity, which routes it to the default tier by accident", i, m.Name)
		}
	}

	if err := c.Input.validate(); err != nil {
		return err
	}

	return c.Unmapped.validate()
}

// validate refuses an unmapped label Alertmanager would reject or that
// would shadow a field this service owns: `alertname` is fixed and
// `severity` has its own field, as in AlertSpec. An empty severity means
// the default, warning.
func (u Unmapped) validate() error {
	keys := make([]string, 0, len(u.Labels))
	for k := range u.Labels {
		keys = append(keys, k)
	}

	sort.Strings(keys)

	for _, k := range keys {
		switch {
		case k == "":
			return fmt.Errorf("unmapped.labels has an empty label name")
		case !promLabelName.MatchString(k):
			return fmt.Errorf("unmapped.labels %q is not a valid Prometheus label name", k)
		case strings.HasPrefix(k, "__"):
			return fmt.Errorf("unmapped.labels %q is reserved: names starting with __ are internal", k)
		case k == "alertname" || k == "severity":
			return fmt.Errorf("unmapped.labels %q is reserved: alertname is fixed and severity is set by unmapped.severity", k)
		}
	}

	return nil
}
