// Package metrics wires the Prometheus registry used across the process:
// the standard Go/process collectors plus the app's own HTTP request
// histogram. There is no global/promauto registry — callers construct a
// prometheus.NewRegistry() and pass it to New, so tests never share state.
package metrics

import (
	"context"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
)

// Metrics holds the collectors this process exposes on /metrics.
type Metrics struct {
	countsMu       sync.Mutex // serialize DB snapshot and both gauge writes
	HTTPDuration   *prometheus.HistogramVec
	SitesCreated   prometheus.Counter
	SitesUpdated   prometheus.Counter
	SitesDeleted   prometheus.Counter
	SitesReaped    prometheus.Counter
	ReapErrors     prometheus.Counter
	SitesActive    prometheus.Gauge
	SitesPermanent prometheus.Gauge
	UploadBytes    prometheus.Counter
}

// New registers the Go runtime collector, the process collector, and the
// HTTP request duration histogram on reg, and returns the handle used to
// observe requests.
func New(reg prometheus.Registerer) *Metrics {
	reg.MustRegister(collectors.NewGoCollector())
	reg.MustRegister(collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}))

	m := &Metrics{
		HTTPDuration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name: "http_request_duration_seconds",
			Help: "HTTP request duration in seconds, by route class.",
		}, []string{"class"}),
		SitesCreated: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "sites_created_total",
			Help: "Total number of sites successfully published.",
		}),
		SitesUpdated: prometheus.NewCounter(prometheus.CounterOpts{Name: "sites_updated_total", Help: "Total durable site replacements."}),
		SitesDeleted: prometheus.NewCounter(prometheus.CounterOpts{Name: "sites_deleted_total", Help: "Total site rows removed by an admin."}),
		SitesReaped: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "sites_reaped_total", Help: "Total site rows removed after expiry.",
		}),
		ReapErrors: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "reap_errors_total", Help: "Total reaper cleanup and sweep errors.",
		}),
		SitesActive: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "sites_active", Help: "Current number of site rows.",
		}),
		SitesPermanent: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "sites_permanent", Help: "Current number of permanent site rows.",
		}),
		UploadBytes: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "upload_bytes_total",
			Help: "Total uploaded ZIP bytes for successfully published sites.",
		}),
	}
	reg.MustRegister(m.HTTPDuration, m.SitesCreated, m.SitesUpdated, m.SitesDeleted, m.SitesReaped, m.ReapErrors, m.SitesActive, m.SitesPermanent, m.UploadBytes)

	return m
}

// RefreshSiteCounts replaces gauges from SQLite rather than estimating deltas.
func (m *Metrics) RefreshSiteCounts(ctx context.Context, db interface {
	Counts(context.Context) (int, int, error)
}) error {
	m.countsMu.Lock()
	defer m.countsMu.Unlock()
	active, permanent, err := db.Counts(ctx)
	if err != nil {
		return err
	}
	m.SitesActive.Set(float64(active))
	m.SitesPermanent.Set(float64(permanent))
	return nil
}
