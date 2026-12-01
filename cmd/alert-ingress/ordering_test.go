// Event-time ordering of stateful mappings (CloudWatch alarms): delivery
// order is not event order, so a late message must not undo a newer one.
// The payloads are testdata/cloudwatch-alarm.json with the alarm name, state
// and StateChangeTime changed, sent through the whole handler.
package main

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const cloudwatchTimeLayout = "2006-01-02T15:04:05.000-0700"

type orderingRig struct {
	t       *testing.T
	fixture *signingFixture
	am      *fakeAlertmanager
	srv     *Server
	raw     []byte
	n       int
}

func newOrderingRig(t *testing.T) *orderingRig {
	t.Helper()

	raw, err := os.ReadFile("testdata/cloudwatch-alarm.json")
	require.NoError(t, err)

	fixture := newSigningFixture(t)
	am := newFakeAlertmanager(t)
	cfg := baseConfig()
	cfg.Topics = []string{alarmTopic}
	cfg.Mappings = cloudwatchMappings(t)
	cfg.ResolveAfter = Duration(time.Hour)

	return &orderingRig{t: t, fixture: fixture, am: am, srv: newTestServer(t, fixture, cfg, am), raw: raw}
}

// send delivers one alarm message and returns the HTTP status. changeTime is
// the payload's StateChangeTime ("" removes the field); snsTime is the
// envelope's Timestamp.
func (r *orderingRig) send(alarm, state string, changeTime time.Time, snsTime string) int {
	r.t.Helper()

	var body map[string]any
	require.NoError(r.t, json.Unmarshal([]byte(fill.Replace(string(r.raw))), &body))

	body["AlarmName"] = alarm
	body["NewStateValue"] = state

	if changeTime.IsZero() {
		delete(body, "StateChangeTime")
	} else {
		body["StateChangeTime"] = changeTime.Format(cloudwatchTimeLayout)
	}

	message, err := json.Marshal(body)
	require.NoError(r.t, err)

	r.n++
	env := r.fixture.sign(r.t, Envelope{
		Type:      "Notification",
		MessageID: alarm + state + string(rune('a'+r.n)),
		TopicArn:  alarmTopic,
		Message:   string(message),
		Timestamp: snsTime,
	})

	return post(r.t, r.srv, env).Code
}

func (r *orderingRig) stale() float64 {
	var m dto.Metric

	require.NoError(r.t, r.srv.Metrics.StaleTransitions.WithLabelValues("cloudwatch-alarm").Write(&m))

	return m.GetCounter().GetValue()
}

func TestStaleAlarmAfterNewerOKIsDropped(t *testing.T) {
	r := newOrderingRig(t)
	t1 := time.Now().UTC().Add(-2 * time.Minute)
	t2 := t1.Add(time.Minute)

	assert.Equal(t, http.StatusOK, r.send("a1", "ALARM", t1, ""))
	assert.Equal(t, http.StatusOK, r.send("a1", "OK", t2, ""))
	assert.Equal(t, http.StatusOK, r.send("a1", "ALARM", t1, ""), "a stale message is acknowledged, not retried")

	require.Len(t, r.am.posts, 2, "the stale ALARM must not reach Alertmanager")
	assert.Equal(t, "OK", r.am.posts[1][0].Annotations["state"])
	assert.Equal(t, float64(1), r.stale())
}

func TestStaleOKAfterNewerAlarmIsDropped(t *testing.T) {
	r := newOrderingRig(t)
	t1 := time.Now().UTC().Add(-2 * time.Minute)
	t2 := t1.Add(time.Minute)

	assert.Equal(t, http.StatusOK, r.send("a2", "OK", t1, ""))
	assert.Equal(t, http.StatusOK, r.send("a2", "ALARM", t2, ""))
	assert.Equal(t, http.StatusOK, r.send("a2", "OK", t1, ""))

	require.Len(t, r.am.posts, 2, "the stale OK must not clear the newer ALARM")
	assert.Equal(t, "ALARM", r.am.posts[1][0].Annotations["state"])
	assert.Equal(t, float64(1), r.stale())
}

// An in-order sequence is posted as it is, and the times Alertmanager gets
// are the event's, with endsAt following resolveAfter from that time.
func TestInOrderSequenceIsUnchangedAndUsesEventTime(t *testing.T) {
	r := newOrderingRig(t)
	t1 := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Millisecond)
	t2 := t1.Add(time.Minute)
	t3 := t2.Add(time.Minute)

	r.send("a3", "ALARM", t1, "")
	r.send("a3", "OK", t2, "")
	r.send("a3", "ALARM", t3, "")

	require.Len(t, r.am.posts, 3)
	assert.Zero(t, r.stale())

	first, second, third := r.am.posts[0][0], r.am.posts[1][0], r.am.posts[2][0]
	assert.True(t, t1.Equal(first.StartsAt), "startsAt is the event time")
	assert.Equal(t, 24*time.Hour, first.EndsAt.Sub(first.StartsAt), "endsAt = event time + the mapping's resolveAfter")
	assert.True(t, t2.Equal(second.StartsAt))
	assert.True(t, second.StartsAt.Equal(second.EndsAt), "a resolve ends at its own event time")
	assert.True(t, t3.Equal(third.StartsAt))
}

// Alarms do not order against each other, and the same event arriving twice
// is applied twice (the same alert again, no change to Alertmanager).
func TestOrderingIsPerAlertAndEqualTimeApplies(t *testing.T) {
	r := newOrderingRig(t)
	t1 := time.Now().UTC().Add(-2 * time.Minute)
	t2 := t1.Add(time.Minute)

	r.send("b1", "OK", t2, "")
	r.send("b2", "ALARM", t1, "")
	r.send("b2", "ALARM", t1, "")

	require.Len(t, r.am.posts, 3)
	assert.Zero(t, r.stale())
}

// Without StateChangeTime the signed SNS Timestamp orders the message; with
// neither it is "now", which cannot be stale against anything applied.
func TestMissingStateChangeTimeFallsBack(t *testing.T) {
	r := newOrderingRig(t)
	t1 := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	t2 := t1.Add(time.Minute)

	assert.Equal(t, http.StatusOK, r.send("c1", "ALARM", time.Time{}, t1.Format(time.RFC3339Nano)))
	assert.True(t, t1.Equal(r.am.posts[0][0].StartsAt), "the SNS Timestamp stands in for the event time")

	assert.Equal(t, http.StatusOK, r.send("c1", "OK", time.Time{}, t2.Format(time.RFC3339Nano)))
	assert.Equal(t, http.StatusOK, r.send("c1", "ALARM", time.Time{}, t1.Format(time.RFC3339Nano)))
	require.Len(t, r.am.posts, 2, "ordering works on the fallback time too")

	before := time.Now().UTC()
	assert.Equal(t, http.StatusOK, r.send("c2", "ALARM", time.Time{}, ""))
	require.Len(t, r.am.posts, 3)
	assert.False(t, r.am.posts[2][0].StartsAt.Before(before), "no time at all means now")
}

// A source clock ahead of ours must not post an alert that has not started.
func TestFutureEventTimeIsClampedToNow(t *testing.T) {
	r := newOrderingRig(t)
	before := time.Now().UTC()

	r.send("d1", "ALARM", before.Add(time.Hour), "")

	require.Len(t, r.am.posts, 1)
	assert.False(t, r.am.posts[0][0].StartsAt.After(time.Now().UTC()))
}

// A mapping with neither `resolved` nor `eventTime` is a one-shot event: it
// starts now and is never held against an earlier one.
func TestOneShotMappingIsNotOrdered(t *testing.T) {
	fixture := newSigningFixture(t)
	am := newFakeAlertmanager(t)
	srv := newTestServer(t, fixture, baseConfig(), am)

	for i, ts := range []string{"2026-01-02T00:00:00.000Z", "2026-01-01T00:00:00.000Z"} {
		env := fixture.sign(t, Envelope{
			Type: "Notification", MessageID: string(rune('x' + i)), TopicArn: "<the security-alerts topic ARN>",
			Message: `{"detail-type":"GuardDuty Finding"}`, Timestamp: ts,
		})
		require.Equal(t, http.StatusOK, post(t, srv, env).Code)
	}

	require.Len(t, am.posts, 2)
	assert.WithinDuration(t, time.Now(), am.posts[1][0].StartsAt, time.Minute)
}

// A mapping's own eventTime template is used when it renders a timestamp.
func TestEventTimeTemplate(t *testing.T) {
	spec := AlertSpec{EventTime: `{{ .when }}`}
	now := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	sns := "2026-04-01T00:00:00Z"

	cases := map[string]time.Time{
		"2026-03-01T10:00:00.250Z":     time.Date(2026, 3, 1, 10, 0, 0, 250_000_000, time.UTC),
		"2026-03-01T10:00:00.250+0100": time.Date(2026, 3, 1, 9, 0, 0, 250_000_000, time.UTC),
		"2026-03-01T10:00:00+01:00":    time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC),
		"not a time":                   time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
		"":                             time.Date(2026, 4, 1, 0, 0, 0, 0, time.UTC),
	}

	for in, want := range cases {
		got, err := eventTime(spec, map[string]any{"when": in}, sns, now)
		require.NoError(t, err, in)
		assert.True(t, want.Equal(got), "%q: got %s want %s", in, got, want)
	}

	// A field the message lacks renders as "<no value>": the SNS time.
	got, err := eventTime(spec, map[string]any{}, "", now)
	require.NoError(t, err)
	assert.True(t, now.Equal(got))

	_, err = eventTime(AlertSpec{EventTime: "{{ .a.b.c }"}, map[string]any{}, sns, now)
	assert.Error(t, err)
}

// A mapping whose eventTime template is broken falls back to
// CloudEventUnmapped like any other broken template, never a drop.
func TestBrokenEventTimeTemplateFallsBackToUnmapped(t *testing.T) {
	r := newOrderingRig(t)
	r.srv.Config.Mappings[0].Alert.EventTime = "{{ .x.y.z }"

	assert.Equal(t, http.StatusOK, r.send("e1", "ALARM", time.Now().UTC(), ""))
	require.Len(t, r.am.posts, 1)
	assert.Equal(t, "CloudEventUnmapped", r.am.posts[0][0].Labels["alertname"])
}

// The record is bounded: the least recently used identity goes first, and
// the eviction is reported.
func TestLedgerIsBoundedLRU(t *testing.T) {
	l := newTransitionLedger(2)
	at := time.Now()
	a, b, c := alertIdentity("m", map[string]string{"n": "a"}), alertIdentity("m", map[string]string{"n": "b"}), alertIdentity("m", map[string]string{"n": "c"})

	assert.Zero(t, l.record(a, at))
	assert.Zero(t, l.record(b, at))
	assert.Zero(t, l.record(a, at.Add(time.Second)), "touching a makes b the oldest")
	assert.Equal(t, 1, l.record(c, at))

	assert.False(t, l.stale(b, at.Add(-time.Hour)), "b was evicted: nothing to be stale against")
	assert.True(t, l.stale(a, at), "a is held at its newest time")
	assert.True(t, l.stale(c, at.Add(-time.Second)))
	assert.False(t, l.stale(c, at))

	l.record(a, at.Add(-time.Hour))
	assert.True(t, l.stale(a, at), "an older record never lowers the newest time")
}

func TestAlertIdentityIgnoresMapOrderAndSplitsAmbiguousLabels(t *testing.T) {
	x := alertIdentity("m", map[string]string{"a": "1", "b": "2"})
	assert.Equal(t, x, alertIdentity("m", map[string]string{"b": "2", "a": "1"}))
	assert.NotEqual(t, x, alertIdentity("other", map[string]string{"a": "1", "b": "2"}))
	assert.NotEqual(t, alertIdentity("m", map[string]string{"ab": "c"}), alertIdentity("m", map[string]string{"a": "bc"}))
}
