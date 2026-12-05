package telemetry

import (
	"net/url"
	"strings"

	"github.com/rs/zerolog"
)

// AccessEvent captures a canonical wide-event JSON log per request.
type AccessEvent struct {
	RequestID    string  `json:"request_id"`
	Tenant       string  `json:"tenant"`
	Route        string  `json:"route"`
	SourceType   string  `json:"source_type,omitempty"`
	SourceURL    string  `json:"source_url,omitempty"`
	OriginHost   string  `json:"origin_host,omitempty"`
	Ops          string  `json:"ops,omitempty"`
	CacheStatus  string  `json:"cache_status"`
	InputFormat  string  `json:"input_format,omitempty"`
	InputWidth   int     `json:"input_width,omitempty"`
	InputHeight  int     `json:"input_height,omitempty"`
	OutputFormat string  `json:"output_format,omitempty"`
	OutputWidth  int     `json:"output_width,omitempty"`
	OutputHeight int     `json:"output_height,omitempty"`
	OutputBytes  int64   `json:"output_bytes"`
	OriginMS     float64 `json:"origin_ms,omitempty"`
	QueueWaitMS  float64 `json:"queue_wait_ms,omitempty"`
	VipsMS       float64 `json:"vips_ms,omitempty"`
	L2MS         float64 `json:"l2_ms,omitempty"`
	TotalMS      float64 `json:"total_ms"`
	Status       int     `json:"status"`
	ErrCode      string  `json:"err_code,omitempty"`
	ErrMsg       string  `json:"err_msg,omitempty"`
}

func (e *AccessEvent) Emit(logger zerolog.Logger) {
	ev := logger.Info()
	if e.Status >= 500 {
		ev = logger.Error()
	} else if e.Status >= 400 {
		ev = logger.Warn()
	}
	ev.Str("event", "access").
		Str("request_id", e.RequestID).
		Str("tenant", e.Tenant).
		Str("route", e.Route).
		Str("source_type", e.SourceType).
		Str("source_url", e.SourceURL).
		Str("origin_host", e.OriginHost).
		Str("ops", e.Ops).
		Str("cache_status", e.CacheStatus).
		Str("input_format", e.InputFormat).
		Int("input_width", e.InputWidth).
		Int("input_height", e.InputHeight).
		Str("output_format", e.OutputFormat).
		Int("output_width", e.OutputWidth).
		Int("output_height", e.OutputHeight).
		Int64("output_bytes", e.OutputBytes).
		Float64("origin_ms", e.OriginMS).
		Float64("queue_wait_ms", e.QueueWaitMS).
		Float64("vips_ms", e.VipsMS).
		Float64("l2_ms", e.L2MS).
		Float64("total_ms", e.TotalMS).
		Int("status", e.Status).
		Str("err_code", e.ErrCode).
		Str("err_msg", e.ErrMsg).
		Msg("request completed")
}

// RedactURL masks sensitive query parameter values in URLs before logging.
func RedactURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return raw
	}
	q := u.Query()
	changed := false
	for k := range q {
		if isSensitiveParam(k) {
			q.Set(k, "REDACTED")
			changed = true
		}
	}
	if !changed {
		return raw
	}
	u.RawQuery = q.Encode()
	return u.String()
}

func isSensitiveParam(k string) bool {
	lk := strings.ToLower(k)
	for _, needle := range []string{
		"signature", "credential", "security-token", "secret", "token",
		"password", "passwd", "auth", "api_key", "apikey", "accesskey",
	} {
		if strings.Contains(lk, needle) {
			return true
		}
	}
	return lk == "sig" || lk == "key"
}
