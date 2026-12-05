package telemetry

import (
	"fmt"
	"net/http"

	"github.com/prometheus/client_golang/prometheus"
)

type Metrics struct {
	RequestsTotal         *prometheus.CounterVec
	RequestDuration       *prometheus.HistogramVec
	ProcessingDuration    *prometheus.HistogramVec
	QueueWaitDuration     *prometheus.HistogramVec
	ProcessingWeightInUse prometheus.Gauge
	CacheOpsTotal         *prometheus.CounterVec
	CacheL2DropsTotal     prometheus.Counter
	OriginDuration        *prometheus.HistogramVec
	OriginBytesTotal      *prometheus.CounterVec
	EgressBytesTotal      *prometheus.CounterVec
	ActiveRequests        prometheus.Gauge
	ActiveConns           prometheus.Gauge
}

func NewMetrics(reg prometheus.Registerer) *Metrics {
	if reg == nil {
		reg = prometheus.DefaultRegisterer
	}
	m := &Metrics{
		RequestsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "media_proxy_requests_total",
			Help: "Total HTTP proxy requests",
		}, []string{"tenant", "route", "status_class", "cache_status"}),

		RequestDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "media_proxy_request_duration_seconds",
			Help:    "Total HTTP request duration in seconds",
			Buckets: []float64{0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}, []string{"route", "status_class", "cache_status"}),

		ProcessingDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "media_proxy_processing_duration_seconds",
			Help:    "libvips processing duration in seconds",
			Buckets: []float64{0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}, []string{"format"}),

		QueueWaitDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "media_proxy_queue_wait_seconds",
			Help:    "Semaphore wait time before processing begins",
			Buckets: []float64{0.001, 0.005, 0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5},
		}, []string{"scope"}),

		ProcessingWeightInUse: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "media_proxy_processing_weight_in_use",
			Help: "Current weighted libvips processing units in use",
		}),

		CacheOpsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "media_proxy_cache_ops_total",
			Help: "Cache operations by tier and result",
		}, []string{"tier", "result"}),

		CacheL2DropsTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "media_proxy_cache_l2_drops_total",
			Help: "Dropped async L2 S3 cache writes due to full queue",
		}),

		OriginDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "media_proxy_origin_duration_seconds",
			Help:    "Origin fetch duration in seconds",
			Buckets: []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10},
		}, []string{"source_type", "status_class"}),

		OriginBytesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "media_proxy_origin_bytes_total",
			Help: "Total bytes fetched from origins",
		}, []string{"source_type"}),

		EgressBytesTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "media_proxy_egress_bytes_total",
			Help: "Total response bytes sent to clients",
		}, []string{"tenant", "route"}),

		ActiveRequests: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "media_proxy_active_requests",
			Help: "Active in-flight proxy requests",
		}),

		ActiveConns: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "media_proxy_active_conns",
			Help: "Active TCP connections",
		}),
	}

	reg.MustRegister(
		m.RequestsTotal,
		m.RequestDuration,
		m.ProcessingDuration,
		m.QueueWaitDuration,
		m.ProcessingWeightInUse,
		m.CacheOpsTotal,
		m.CacheL2DropsTotal,
		m.OriginDuration,
		m.OriginBytesTotal,
		m.EgressBytesTotal,
		m.ActiveRequests,
		m.ActiveConns,
	)
	return m
}

func StatusClass(code int) string {
	if code <= 0 {
		return "unknown"
	}
	if code == http.StatusNotModified {
		return "3xx"
	}
	return fmt.Sprintf("%dxx", code/100)
}
