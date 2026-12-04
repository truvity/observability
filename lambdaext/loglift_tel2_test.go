package lambdaext_test

import (
	"encoding/hex"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/truvity/observability/lambdaext"
	collogs "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
)

// The OpenTelemetry log data model's names: timestamp, severity_text,
// severity_number, body, attributes, trace_id, span_id. The legacy names
// (level, msg, time) keep working; the data-model name wins when both are there.

func TestFunctionLogTEL2AndLegacyLines(t *testing.T) {
	stamp := fixedNow.Add(-time.Minute).Format(time.RFC3339Nano)
	older := fixedNow.Add(-time.Hour).Format(time.RFC3339Nano)
	wantTime := uint64(fixedNow.Add(-time.Minute).UnixNano())
	ids := `"trace_id":"` + liftTrace + `","span_id":"` + liftSpan + `"`

	cases := []struct {
		name  string
		line  string
		sev   int32
		text  string
		body  string
		time  uint64 // 0: the event's own time stays
		attrs map[string]any
	}{
		{
			name: "data-model line",
			line: `{"timestamp":"` + stamp + `","severity_text":"ERROR","severity_number":17,"body":"boom",` +
				`"attributes":{"user":"u1","attempt":3,"ratio":0.5,"ok":true,"nested":{"a":1},"gone":null},` + ids + `}`,
			sev: lambdaext.SeverityError, text: "ERROR", body: "boom", time: wantTime,
			attrs: map[string]any{"event.name": "function", "user": "u1", "attempt": int64(3), "ratio": 0.5, "ok": "true", "nested": `{"a":1}`},
		},
		{
			name: "legacy level, msg, time",
			line: `{"time":"` + stamp + `","level":"warn","msg":"retrying","attempt":3,` + ids + `}`,
			sev:  lambdaext.SeverityWarn, body: "retrying", time: wantTime,
			attrs: map[string]any{"event.name": "function", "attempt": int64(3)},
		},
		{
			name: "mixed: the data-model names win, the shadowed legacy keys stay attributes",
			line: `{"time":"` + older + `","timestamp":"` + stamp + `","level":"debug","severity_text":"WARN","msg":"old","body":"new",` +
				`"attributes":{"a":1},"x":2}`,
			sev: lambdaext.SeverityWarn, text: "WARN", body: "new", time: wantTime,
			attrs: map[string]any{"event.name": "function", "a": int64(1), "x": int64(2), "level": "debug", "msg": "old", "time": older},
		},
		{
			name: "mixed: legacy keys fill what the data-model names leave out",
			line: `{"level":"error","msg":"legacy body","attributes":{"a":1}}`,
			sev:  lambdaext.SeverityError, body: "legacy body",
			attrs: map[string]any{"event.name": "function", "a": int64(1)},
		},
		{
			name: "severity_text only, a known word",
			line: `{"severity_text":"Warning","body":"m"}`,
			sev:  lambdaext.SeverityWarn, text: "Warning", body: "m",
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "severity_text only, not a known word: the text is kept, the number is INFO",
			line: `{"severity_text":"verbose","body":"m"}`,
			sev:  lambdaext.SeverityInfo, text: "verbose", body: "m",
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "severity_text only, not a known word, with a legacy level for the number",
			line: `{"severity_text":"verbose","level":"error","body":"m"}`,
			sev:  lambdaext.SeverityError, text: "verbose", body: "m",
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "severity_number only",
			line: `{"severity_number":13,"body":"m"}`,
			sev:  lambdaext.SeverityWarn, body: "m",
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "severity_number only, a finer number is kept",
			line: `{"severity_number":18,"body":"m"}`,
			sev:  18, body: "m",
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "both severities, the text is not re-derived from the number",
			line: `{"severity_number":17,"severity_text":"Oops","body":"m"}`,
			sev:  lambdaext.SeverityError, text: "Oops", body: "m",
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "severity_number out of range or not an integer stays an attribute",
			line: `{"severity_number":25,"severity_text":"error","body":"m","level":"warn"}`,
			sev:  lambdaext.SeverityError, text: "error", body: "m",
			attrs: map[string]any{"event.name": "function", "severity_number": int64(25), "level": "warn"},
		},
		{
			name: "severity_number as a string is not a number",
			line: `{"severity_number":"17","body":"m"}`,
			sev:  lambdaext.SeverityInfo, body: "m",
			attrs: map[string]any{"event.name": "function", "severity_number": "17"},
		},
		{
			name: "a body that is not a string is its JSON text",
			line: `{"body":{"event":"saved","id":7}}`,
			sev:  lambdaext.SeverityInfo, body: `{"event":"saved","id":7}`,
			attrs: map[string]any{"event.name": "function"},
		},
		{
			name: "a numeric body",
			line: `{"body":42,"msg":"ignored"}`,
			sev:  lambdaext.SeverityInfo, body: "42",
			attrs: map[string]any{"event.name": "function", "msg": "ignored"},
		},
		{
			name: "attributes member wins over a top-level key of the same name",
			line: `{"body":"m","k":"top","attributes":{"k":"nested"}}`,
			sev:  lambdaext.SeverityInfo, body: "m",
			attrs: map[string]any{"event.name": "function", "k": "nested"},
		},
		{
			name: "attributes that is not an object stays an attribute",
			line: `{"body":"m","attributes":"flat"}`,
			sev:  lambdaext.SeverityInfo, body: "m",
			attrs: map[string]any{"event.name": "function", "attributes": "flat"},
		},
		{
			name: "attributes members in a namespace the extension owns are renamed",
			line: `{"body":"m","attributes":{"service.name":"fake","requestId":"r1"}}`,
			sev:  lambdaext.SeverityInfo, body: "m",
			attrs: map[string]any{"event.name": "function", "log.attr.service.name": "fake", "log.attr.requestId": "r1"},
		},
		{
			name: "non-JSON line, unchanged",
			line: "severity_text=ERROR body=boom",
			sev:  lambdaext.SeverityInfo, body: "severity_text=ERROR body=boom",
			attrs: map[string]any{"event.name": "function"},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := mapOne(t, fnLine(t, c.line))
			if rec.Severity != c.sev || rec.SeverityText != c.text || rec.Body != c.body {
				t.Errorf("severity %d text %q body %q, want %d %q %q", rec.Severity, rec.SeverityText, rec.Body, c.sev, c.text, c.body)
			}
			if c.time != 0 && rec.TimeUnixNano != c.time {
				t.Errorf("time %d, want %d", rec.TimeUnixNano, c.time)
			}
			got := attrs(rec)
			delete(got, "requestId")
			if !reflect.DeepEqual(got, c.attrs) {
				t.Errorf("attributes %v, want %v", got, c.attrs)
			}
		})
	}
}

func TestFunctionLogTEL2KeysAreNotDuplicatedAsAttributes(t *testing.T) {
	rec := mapOne(t, fnLine(t, `{"timestamp":"`+fixedNow.Add(-time.Second).Format(time.RFC3339Nano)+
		`","severity_text":"INFO","severity_number":9,"body":"b","attributes":{"a":1},"trace_id":"`+liftTrace+`","span_id":"`+liftSpan+`"}`))
	if hex.EncodeToString(rec.TraceID) != liftTrace || hex.EncodeToString(rec.SpanID) != liftSpan {
		t.Fatalf("trace %x span %x", rec.TraceID, rec.SpanID)
	}
	for _, k := range []string{"timestamp", "severity_text", "severity_number", "body", "attributes", "trace_id", "span_id"} {
		if _, ok := attrs(rec)[k]; ok {
			t.Errorf("%s must be lifted, not kept as an attribute", k)
		}
	}
}

func TestFunctionLogTEL2AttributesAreBoundedAndOrdered(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"body":"many","attributes":{`)
	for i := range 100 {
		if i > 0 {
			b.WriteString(",")
		}
		b.WriteString(`"k` + string(rune('a'+i/26)) + string(rune('a'+i%26)) + `":1`)
	}
	b.WriteString(`}}`)
	rec := mapOne(t, fnLine(t, b.String()))
	if n := len(rec.Attrs); n != 1+64+1 { // event.name, the 64, the marker
		t.Fatalf("%d attributes", n)
	}
	if rec.Attrs[1].Key != "kaa" || rec.Attrs[64].Key != "kcl" || attrs(rec)["log.attrs_truncated"] != "true" {
		t.Errorf("first %q last %q attrs %v", rec.Attrs[1].Key, rec.Attrs[64].Key, attrs(rec)["log.attrs_truncated"])
	}
	long := strings.Repeat("v", 10<<10)
	rec = mapOne(t, fnLine(t, `{"body":"m","attributes":{"`+strings.Repeat("k", 500)+`":"x","big":"`+long+`"}}`))
	for _, a := range rec.Attrs {
		if len(a.Key) > 128 || len(a.Str) > 4<<10+len("...[truncated]") {
			t.Errorf("attribute %q is %d/%d bytes", a.Key[:min(10, len(a.Key))], len(a.Key), len(a.Str))
		}
	}
}

func TestFunctionLogTEL2SeverityTextReachesTheWire(t *testing.T) {
	rec := mapOne(t, fnLine(t, `{"severity_text":"Warning","severity_number":14,"body":"m"}`))
	payload := lambdaext.EncodeLogs(lambdaext.Resource(func(string) string { return "" }), []*lambdaext.LogRecord{rec})
	var req collogs.ExportLogsServiceRequest
	if err := proto.Unmarshal(payload, &req); err != nil {
		t.Fatal(err)
	}
	g := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]
	if g.SeverityText != "Warning" || g.SeverityNumber != 14 || g.Body.GetStringValue() != "m" {
		t.Fatalf("record %v", g)
	}
	// With no severity_text the text is the short name of the number.
	rec = mapOne(t, fnLine(t, `{"severity_number":3,"body":"m"}`))
	payload = lambdaext.EncodeLogs(lambdaext.Resource(func(string) string { return "" }), []*lambdaext.LogRecord{rec})
	if err := proto.Unmarshal(payload, &req); err != nil {
		t.Fatal(err)
	}
	if g := req.ResourceLogs[0].ScopeLogs[0].LogRecords[0]; g.SeverityText != "TRACE" || g.SeverityNumber != 3 {
		t.Fatalf("record %v", g)
	}
}
