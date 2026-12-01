package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	commonpb "go.opentelemetry.io/proto/otlp/common/v1"
	logspb "go.opentelemetry.io/proto/otlp/logs/v1"
	resourcepb "go.opentelemetry.io/proto/otlp/resource/v1"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

// maxResponseBytes bounds how much of a collector's answer is read. A
// partial-success answer is a count and one message.
const maxResponseBytes = 1 << 20

// maxLoggedMessage bounds the receiver's error_message in a log line.
const maxLoggedMessage = 1024

// OTLPSink posts events as OTLP/HTTP protobuf to the collector in the same pod.
//
// The records look like the `awscloudwatch` receiver's: resource attributes
// aws.region, cloudwatch.log.group.name and cloudwatch.log.stream, the event
// text as the body, the event time as the record timestamp. The collector's
// filter and transform processors are therefore the same in both read modes.
//
// A 2xx answer can carry a `partial_success`: the receiver accepted the
// request but dropped `rejected_log_records` of it, with an `error_message`.
// OTLP forbids retrying such a request, so the batch is not re-sent and the
// reader's position still advances; what the sink does is make the loss
// visible, once per answer: the rejected count in
// `cwlogs_insights_otlp_rejected_records_total`, a warning-only answer (a
// message with nothing rejected) in `cwlogs_insights_otlp_warnings_total`,
// and the message in a warn-level log line. Metrics and Logger are optional.
type OTLPSink struct {
	URL      string
	Region   string
	LogGroup string
	HTTP     *http.Client
	Retries  int
	Sleep    func(ctx context.Context, d time.Duration) error
	Metrics  *Metrics
	Logger   *slog.Logger
}

// PartialSuccess is what a 2xx answer reported beyond plain success.
type PartialSuccess struct {
	// Rejected is rejected_log_records: records the receiver dropped.
	Rejected int64
	// Message is error_message: the receiver's explanation or warning.
	Message string
}

func str(k, v string) *commonpb.KeyValue {
	return &commonpb.KeyValue{Key: k, Value: &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: v}}}
}

// Request builds the OTLP request for events (one ResourceLogs per stream).
func (s *OTLPSink) Request(events []Event, observed time.Time) *collogs.ExportLogsServiceRequest {
	var order []string

	byStream := map[string][]*logspb.LogRecord{}

	for _, e := range events {
		if _, ok := byStream[e.Stream]; !ok {
			order = append(order, e.Stream)
		}

		byStream[e.Stream] = append(byStream[e.Stream], &logspb.LogRecord{
			TimeUnixNano:         uint64(e.Timestamp.UnixNano()),
			ObservedTimeUnixNano: uint64(observed.UnixNano()),
			Body:                 &commonpb.AnyValue{Value: &commonpb.AnyValue_StringValue{StringValue: e.Message}},
		})
	}

	req := &collogs.ExportLogsServiceRequest{}

	for _, stream := range order {
		req.ResourceLogs = append(req.ResourceLogs, &logspb.ResourceLogs{
			Resource: &resourcepb.Resource{Attributes: []*commonpb.KeyValue{
				str("aws.region", s.Region),
				str("cloudwatch.log.group.name", s.LogGroup),
				str("cloudwatch.log.stream", stream),
			}},
			ScopeLogs: []*logspb.ScopeLogs{{LogRecords: byStream[stream]}},
		})
	}

	return req
}

// Emit sends events, retrying while the collector is not up yet.
func (s *OTLPSink) Emit(ctx context.Context, events []Event) error {
	body, err := proto.Marshal(s.Request(events, time.Now()))
	if err != nil {
		return err
	}

	delay := time.Second

	var last error

	for attempt := 0; attempt < s.Retries; attempt++ {
		ps, err := s.post(ctx, body)
		if last = err; last == nil {
			// Accounted here, after the attempt that succeeded, and never for a
			// failed attempt: a retried request is counted once.
			s.report(ps, len(events))

			return nil
		}

		if err := s.Sleep(ctx, delay); err != nil {
			return err
		}

		delay = min(delay*2, 30*time.Second)
	}

	return last
}

// report makes a partial-success answer visible. A plain success is silent.
func (s *OTLPSink) report(ps PartialSuccess, sent int) {
	rejected := max(ps.Rejected, 0)

	if rejected == 0 && ps.Message == "" {
		return
	}

	msg := ps.Message
	if len(msg) > maxLoggedMessage {
		msg = msg[:maxLoggedMessage] + "..."
	}

	if rejected > 0 {
		if s.Metrics != nil {
			s.Metrics.otlpRejected.Add(float64(rejected))
		}

		if s.Logger != nil {
			s.Logger.Warn("collector rejected log records (partial success, not retried)",
				"rejected", rejected, "sent", sent, "error_message", msg)
		}

		return
	}

	if s.Metrics != nil {
		s.Metrics.otlpWarnings.Inc()
	}

	if s.Logger != nil {
		s.Logger.Warn("collector accepted the records with a warning (partial success)",
			"sent", sent, "error_message", msg)
	}
}

func (s *OTLPSink) post(ctx context.Context, body []byte) (PartialSuccess, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.URL, bytes.NewReader(body))
	if err != nil {
		return PartialSuccess{}, err
	}

	req.Header.Set("Content-Type", "application/x-protobuf")

	resp, err := s.HTTP.Do(req)
	if err != nil {
		return PartialSuccess{}, err
	}

	defer func() { _ = resp.Body.Close() }()

	raw, _ := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))

	if resp.StatusCode/100 != 2 {
		return PartialSuccess{}, fmt.Errorf("collector answered %s", resp.Status)
	}

	// The request was accepted. An answer that cannot be read is never an
	// error: failing here would re-send a batch the receiver already took.
	ps, err := decodeResponse(resp.Header.Get("Content-Type"), raw)
	if err != nil && s.Logger != nil {
		s.Logger.Warn("collector answered 2xx with a body that is not an ExportLogsServiceResponse", "error", err.Error())
	}

	return ps, nil
}

// decodeResponse reads the partial_success of a 2xx ExportLogsServiceResponse:
// protobuf (the encoding of the request, and the default), or JSON when the
// content type says so. An empty body is a plain success.
func decodeResponse(contentType string, raw []byte) (PartialSuccess, error) {
	if len(raw) == 0 {
		return PartialSuccess{}, nil
	}

	var resp collogs.ExportLogsServiceResponse

	mt, _, _ := mime.ParseMediaType(contentType)

	var err error
	if mt == "application/json" || strings.HasSuffix(mt, "+json") {
		err = protojson.UnmarshalOptions{DiscardUnknown: true}.Unmarshal(raw, &resp)
	} else {
		err = proto.Unmarshal(raw, &resp)
	}

	if err != nil {
		return PartialSuccess{}, err
	}

	return PartialSuccess{
		Rejected: resp.GetPartialSuccess().GetRejectedLogRecords(),
		Message:  resp.GetPartialSuccess().GetErrorMessage(),
	}, nil
}
