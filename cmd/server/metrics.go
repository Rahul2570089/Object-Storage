package main

import (
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
)

// All metrics live in the default registry, which promhttp.Handler() serves at
// /metrics together with the standard Go runtime and process collectors.
var (
	httpRequests = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "storage_http_requests_total",
		Help: "HTTP requests by operation and status code.",
	}, []string{"operation", "code"})

	httpDuration = promauto.NewHistogramVec(prometheus.HistogramOpts{
		Name:    "storage_http_request_duration_seconds",
		Help:    "HTTP request latency by operation, including body transfer time.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30, 60, 120},
	}, []string{"operation"})

	httpInFlight = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "storage_http_in_flight_requests",
		Help: "Requests currently being served.",
	})

	// Compression ratio = ingested_logical / ingested_stored.
	ingestedLogical = promauto.NewCounter(prometheus.CounterOpts{
		Name: "storage_ingested_logical_bytes_total",
		Help: "Bytes of object data received (before compression).",
	})
	ingestedStored = promauto.NewCounter(prometheus.CounterOpts{
		Name: "storage_ingested_stored_bytes_total",
		Help: "Bytes written to disk for received objects (after compression).",
	})

	objectsExpired = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "storage_objects_expired_total",
		Help: "Objects deleted by lifecycle rules.",
	}, []string{"bucket"})
	lifecycleRuns = promauto.NewCounter(prometheus.CounterOpts{
		Name: "storage_lifecycle_runs_total",
		Help: "Completed lifecycle passes.",
	})
	lifecycleLastRun = promauto.NewGauge(prometheus.GaugeOpts{
		Name: "storage_lifecycle_last_run_timestamp_seconds",
		Help: "Unix time of the last completed lifecycle pass (alert if this stops moving).",
	})

	// source: "verify" (SHA-256 differs), "size" (file size differs from
	// metadata), "decode" (zstd stream is damaged or truncated).
	checksumFailures = promauto.NewCounterVec(prometheus.CounterOpts{
		Name: "storage_checksum_failures_total",
		Help: "Detected data corruption, by how it was detected.",
	}, []string{"source"})
)

func init() {
	// Export zeros from the start so alerts and dashboards see the series.
	for _, s := range []string{"verify", "size", "decode"} {
		checksumFailures.WithLabelValues(s)
	}
}

// operationFor maps a request to a small, fixed set of label values. Never use
// the raw path or method as a label: clients control them.
func operationFor(r *http.Request) string {
	p := r.URL.Path
	switch {
	case p == "/health":
		return "health"
	case p == "/metrics":
		return "metrics"
	case p == "/buckets":
		return "list_buckets"
	case strings.HasPrefix(p, "/buckets/"):
		if _, sub, ok := strings.Cut(strings.TrimPrefix(p, "/buckets/"), "/"); ok {
			if sub == "lifecycle" {
				switch r.Method {
				case http.MethodGet:
					return "get_lifecycle"
				case http.MethodPut:
					return "put_lifecycle"
				case http.MethodDelete:
					return "delete_lifecycle"
				}
			}
			return "other"
		}
		switch r.Method {
		case http.MethodPut:
			return "create_bucket"
		case http.MethodDelete:
			return "delete_bucket"
		}
	case strings.HasPrefix(p, "/objects/"):
		if !strings.Contains(strings.TrimPrefix(p, "/objects/"), "/") {
			return "list_objects"
		}
		switch r.Method {
		case http.MethodPut:
			return "put_object"
		case http.MethodGet:
			return "get_object"
		case http.MethodHead:
			return "head_object"
		case http.MethodDelete:
			return "delete_object"
		}
	}
	return "other"
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wrote {
		r.status, r.wrote = code, true
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wrote {
		r.status, r.wrote = http.StatusOK, true
	}
	return r.ResponseWriter.Write(b)
}

// ReadFrom keeps net/http's zero-copy path (sendfile) available for plain
// objects; without it the wrapper would hide io.ReaderFrom.
func (r *statusRecorder) ReadFrom(src io.Reader) (int64, error) {
	if !r.wrote {
		r.status, r.wrote = http.StatusOK, true
	}
	return io.Copy(r.ResponseWriter, src)
}

func (r *statusRecorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

func metricsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		op := operationFor(r)
		if op == "metrics" { // don't let scrapes show up in their own numbers
			next.ServeHTTP(w, r)
			return
		}
		httpInFlight.Inc()
		defer httpInFlight.Dec()

		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)

		httpRequests.WithLabelValues(op, strconv.Itoa(rec.status)).Inc()
		httpDuration.WithLabelValues(op).Observe(time.Since(start).Seconds())
	})
}
