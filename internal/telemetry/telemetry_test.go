package telemetry

import (
	"bytes"
	"encoding/json"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/rs/zerolog"
)

func TestRedactURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "redacts presign and token query params",
			in:   "https://s3.example.com/a.jpg?X-Amz-Signature=deadbeef&v=2&token=xyz",
			want: "https://s3.example.com/a.jpg?X-Amz-Signature=REDACTED&token=REDACTED&v=2",
		},
		{
			name: "leaves clean urls unchanged",
			in:   "https://cdn.example.com/a.jpg?w=400&v=1",
			want: "https://cdn.example.com/a.jpg?w=400&v=1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := RedactURL(tc.in); got != tc.want {
				t.Fatalf("RedactURL() = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestTelemetry_MetricsTimingAndAccessLog(t *testing.T) {
	reg := prometheus.NewRegistry()
	m := NewMetrics(reg)
	m.RequestsTotal.WithLabelValues("acme", "transform", "2xx", "L1_HIT").Inc()

	var st ServerTiming
	st.AddDesc("cache", "l2_hit")
	st.Add("l2", "", 21500*time.Microsecond)
	if got := st.Header(); got != `cache;desc="l2_hit", l2;dur=21.50` {
		t.Fatalf("unexpected Server-Timing header: %q", got)
	}

	var logBuf bytes.Buffer
	logger := zerolog.New(&logBuf)
	ev := AccessEvent{
		RequestID:   "req-1",
		Tenant:      "acme",
		Route:       "transform",
		CacheStatus: "L1_HIT",
		OutputBytes: 1234,
		TotalMS:     4.2,
		Status:      200,
	}
	ev.Emit(logger)
	var decoded map[string]any
	if err := json.Unmarshal(logBuf.Bytes(), &decoded); err != nil {
		t.Fatalf("expected valid JSON access log, got %v: %s", err, logBuf.String())
	}
	if decoded["tenant"] != "acme" || decoded["cache_status"] != "L1_HIT" {
		t.Fatalf("unexpected decoded log: %+v", decoded)
	}
}
