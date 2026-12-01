package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// staticWindow answers every window with the same two events.
type staticWindow struct{ events []Event }

func (w staticWindow) Window(context.Context, time.Time, time.Time) ([]Event, error) {
	return w.events, nil
}

// receiver is a collector double: it answers each request with the status,
// content type and body it is told to, and counts the requests.
type receiver struct {
	status      int
	contentType string
	body        []byte
	calls       atomic.Int32
	srv         *httptest.Server
}

func newReceiver(t *testing.T, status int, contentType string, body []byte) *receiver {
	t.Helper()

	r := &receiver{status: status, contentType: contentType, body: body}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		r.calls.Add(1)

		_, _ = io.Copy(io.Discard, req.Body)

		if r.contentType != "" {
			w.Header().Set("Content-Type", r.contentType)
		}

		w.WriteHeader(r.status)
		_, _ = w.Write(r.body)
	}))

	t.Cleanup(r.srv.Close)

	return r
}

func partial(t *testing.T, rejected int64, msg string) []byte {
	t.Helper()

	b, err := proto.Marshal(&collogs.ExportLogsServiceResponse{
		PartialSuccess: &collogs.ExportLogsPartialSuccess{RejectedLogRecords: rejected, ErrorMessage: msg},
	})
	require.NoError(t, err)

	return b
}

type fixture struct {
	poller *Poller
	m      *Metrics
	logs   *bytes.Buffer
	path   string
	rcv    *receiver
}

func newFixture(t *testing.T, rcv *receiver) *fixture {
	t.Helper()

	m := metrics()
	logs := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	sink := &OTLPSink{
		URL: rcv.srv.URL, Region: "eu-x-1", LogGroup: "/aws/eks/c/cluster", HTTP: rcv.srv.Client(), Retries: 3,
		Sleep: func(context.Context, time.Duration) error { return nil }, Metrics: m, Logger: logger,
	}
	src := staticWindow{events: []Event{ev(1, t0.Add(-30*time.Second)), ev(2, t0.Add(-20*time.Second))}}
	path := filepath.Join(t.TempDir(), "state.json")

	p := poller(t, src, sink, m, NewState(), path)
	p.Logger = logger

	return &fixture{poller: p, m: m, logs: logs, path: path, rcv: rcv}
}

func (f *fixture) rejected() float64 { return counterValue(f.m.otlpRejected) }
func (f *fixture) warnings() float64 { return counterValue(f.m.otlpWarnings) }

func TestOTLPFullSuccessIsQuiet(t *testing.T) {
	for name, c := range map[string]struct {
		contentType string
		body        []byte
	}{
		"empty body":          {"application/x-protobuf", nil},
		"empty response":      {"application/x-protobuf", partialEmpty(t)},
		"no content type":     {"", nil},
		"empty JSON object":   {"application/json", []byte(`{}`)},
		"partial_success {}":  {"application/json", []byte(`{"partialSuccess":{}}`)},
		"zero and no message": {"application/x-protobuf", partial(t, 0, "")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, newReceiver(t, http.StatusOK, c.contentType, c.body))

			require.NoError(t, f.poller.Poll(context.Background(), t0))
			assert.Zero(t, f.rejected())
			assert.Zero(t, f.warnings())
			assert.NotContains(t, f.logs.String(), "level=WARN")
			assert.Equal(t, float64(2), counterValue(f.m.events))
			assert.Len(t, f.poller.State.Seen, 2)
		})
	}
}

func partialEmpty(t *testing.T) []byte {
	t.Helper()

	b, err := proto.Marshal(&collogs.ExportLogsServiceResponse{})
	require.NoError(t, err)

	return b
}

func TestOTLPRejectedRecordsAreCountedOnceAndNotRetried(t *testing.T) {
	for name, rejected := range map[string]int64{"one of two": 1, "all": 2} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, newReceiver(t, http.StatusOK, "application/x-protobuf", partial(t, rejected, "bad attribute <redacted>")))

			require.NoError(t, f.poller.Poll(context.Background(), t0))
			assert.Equal(t, float64(rejected), f.rejected())
			assert.Zero(t, f.warnings(), "a rejection is not a warning-only answer")
			assert.EqualValues(t, 1, f.rcv.calls.Load(), "partial success is never retried")

			// The position still advances, and the same events, polled again
			// from the persisted state, are not re-sent or counted twice.
			assert.Equal(t, t0, f.poller.State.Watermark)

			persisted, err := LoadState(f.path)
			require.NoError(t, err)
			assert.Equal(t, t0, persisted.Watermark)

			f.poller.State = persisted

			require.NoError(t, f.poller.Poll(context.Background(), t0.Add(time.Second)))
			assert.EqualValues(t, 1, f.rcv.calls.Load())
			assert.Equal(t, float64(rejected), f.rejected())

			out := f.logs.String()
			assert.Contains(t, out, "level=WARN")
			assert.Contains(t, out, "rejected="+map[int64]string{1: "1", 2: "2"}[rejected])
			assert.Contains(t, out, "bad attribute")
			assert.Equal(t, 1, strings.Count(out, "collector rejected log records"))
		})
	}
}

func TestOTLPRejectedRecordsInJSONAnswer(t *testing.T) {
	body, err := protojson.Marshal(&collogs.ExportLogsServiceResponse{
		PartialSuccess: &collogs.ExportLogsPartialSuccess{RejectedLogRecords: 1, ErrorMessage: "json says no"},
	})
	require.NoError(t, err)

	f := newFixture(t, newReceiver(t, http.StatusOK, "application/json; charset=utf-8", body))

	require.NoError(t, f.poller.Poll(context.Background(), t0))
	assert.Equal(t, float64(1), f.rejected())
	assert.Contains(t, f.logs.String(), "json says no")
}

func TestOTLPWarningOnlyIsVisibleWithoutALossCount(t *testing.T) {
	f := newFixture(t, newReceiver(t, http.StatusOK, "application/x-protobuf", partial(t, 0, "clock skew on 2 records")))

	require.NoError(t, f.poller.Poll(context.Background(), t0))
	assert.Zero(t, f.rejected(), "nothing was rejected")
	assert.Equal(t, float64(1), f.warnings())
	assert.EqualValues(t, 1, f.rcv.calls.Load())
	assert.Contains(t, f.logs.String(), "level=WARN")
	assert.Contains(t, f.logs.String(), "clock skew on 2 records")
	assert.Len(t, f.poller.State.Seen, 2)
}

func TestOTLPUnreadableAnswerIsNotRetried(t *testing.T) {
	// The receiver took the request; an answer that is not a response
	// message must not make the reader send the batch again.
	f := newFixture(t, newReceiver(t, http.StatusOK, "application/x-protobuf", []byte{0xff, 0xff, 0xff}))

	require.NoError(t, f.poller.Poll(context.Background(), t0))
	assert.EqualValues(t, 1, f.rcv.calls.Load())
	assert.Zero(t, f.rejected())
	assert.Contains(t, f.logs.String(), "not an ExportLogsServiceResponse")
}

func TestOTLPUnavailableLeavesTheWindowRetryable(t *testing.T) {
	rcv := newReceiver(t, http.StatusServiceUnavailable, "application/x-protobuf", nil)
	f := newFixture(t, rcv)

	require.Error(t, f.poller.Poll(context.Background(), t0))
	assert.EqualValues(t, 3, rcv.calls.Load(), "a 503 is retried by the sink")
	assert.True(t, f.poller.State.Watermark.IsZero())
	assert.Empty(t, f.poller.State.Seen)
	assert.Zero(t, counterValue(f.m.events))
	assert.Zero(t, f.rejected())
	assert.Zero(t, f.warnings())

	// The collector recovers: the next poll re-reads the same window and
	// delivers it.
	rcv.status = http.StatusOK
	rcv.body = nil

	require.NoError(t, f.poller.Poll(context.Background(), t0.Add(time.Second)))
	assert.EqualValues(t, 4, rcv.calls.Load())
	assert.Len(t, f.poller.State.Seen, 2)
}

func TestOTLPRejectionOnARetriedRequestIsCountedOnce(t *testing.T) {
	// 503, then a 200 with a rejection: only the answer that was accepted
	// is accounted.
	var n atomic.Int32

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)

		if n.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)

			return
		}

		w.Header().Set("Content-Type", "application/x-protobuf")
		_, _ = w.Write(partial(t, 1, "one dropped"))
	}))
	defer srv.Close()

	m := metrics()
	sink := &OTLPSink{URL: srv.URL, HTTP: srv.Client(), Retries: 3, Metrics: m,
		Sleep: func(context.Context, time.Duration) error { return nil }}

	require.NoError(t, sink.Emit(context.Background(), []Event{ev(1, t0), ev(2, t0)}))
	assert.EqualValues(t, 2, n.Load())
	assert.Equal(t, float64(1), counterValue(m.otlpRejected))
}

func TestOTLPSinkWithoutMetricsOrLoggerDoesNotPanic(t *testing.T) {
	rcv := newReceiver(t, http.StatusOK, "application/x-protobuf", partial(t, 1, "x"))
	sink := &OTLPSink{URL: rcv.srv.URL, HTTP: rcv.srv.Client(), Retries: 1,
		Sleep: func(context.Context, time.Duration) error { return nil }}

	require.NoError(t, sink.Emit(context.Background(), []Event{ev(1, t0)}))
}

func counterValue(c prometheus.Counter) float64 {
	var out dto.Metric

	if err := c.Write(&out); err != nil {
		panic(err)
	}

	return out.GetCounter().GetValue()
}
