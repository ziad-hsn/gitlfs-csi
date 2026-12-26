// Package metrics exposes what the driver does as Prometheus metrics.
package metrics

import (
	"errors"
	"log/slog"
	"net/http"
	"time"

	grpcprom "github.com/grpc-ecosystem/go-grpc-middleware/providers/prometheus"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"google.golang.org/grpc"

	"github.com/ziad-hsn/gitlfs-csi/internal/volumes"
)

// namespace starts the name of every metric of the driver itself.
const namespace = "gitlfs_csi"

// The values of the result label.
const (
	resultSuccess = "success"
	resultFailure = "failure"
)

// Metrics holds the driver's metrics and the registry they are in. The store of volumes reports
// its clones to it, and a gRPC server its calls.
type Metrics struct {
	registry *prometheus.Registry
	log      *slog.Logger

	clones *prometheus.HistogramVec
	calls  *grpcprom.ServerMetrics
}

// New returns the metrics of a driver of the given version. Failures to produce a metric at a
// scrape are written to log.
func New(version string, log *slog.Logger) (*Metrics, error) {
	if log == nil {
		return nil, errors.New("metrics need a logger")
	}
	m := &Metrics{
		registry: prometheus.NewRegistry(),
		log:      log,
		clones: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "clone_duration_seconds",
			Help: "Time the clone of one volume took, until its files were complete or the clone failed.",
			// 1 s to 4096 s: a commit of small files takes seconds, one with many large files an hour.
			Buckets: prometheus.ExponentialBuckets(1, 2, 13),
		}, []string{"result"}),
		calls: grpcprom.NewServerMetrics(),
	}
	build := prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: namespace, Name: "build_info",
		Help:        "The version of the driver. The value is always 1.",
		ConstLabels: prometheus.Labels{"version": version},
	})
	build.Set(1)
	for _, c := range []prometheus.Collector{
		m.clones, m.calls, build,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	} {
		if err := m.registry.Register(c); err != nil {
			return nil, err
		}
	}
	// Both results exist from the start, so the first failure is an increase and not a new series.
	m.clones.WithLabelValues(resultSuccess)
	m.clones.WithLabelValues(resultFailure)
	return m, nil
}

// Register adds collectors of another part of the driver to what is served.
func (m *Metrics) Register(collectors ...prometheus.Collector) error {
	for _, c := range collectors {
		if err := m.registry.Register(c); err != nil {
			return err
		}
	}
	return nil
}

// CloneDone records how long the clone of a volume took and whether it failed.
func (m *Metrics) CloneDone(took time.Duration, err error) {
	result := resultSuccess
	if err != nil {
		result = resultFailure
	}
	m.clones.WithLabelValues(result).Observe(took.Seconds())
}

// Usage is the part of the store of volumes the metrics read.
type Usage interface {
	Usage() (volumes.Usage, error)
}

// WatchStore adds a gauge for what the store holds. It is read from the store at every scrape.
func (m *Metrics) WatchStore(s Usage) error {
	return m.registry.Register(&storeCollector{
		store:   s,
		volumes: prometheus.NewDesc(prometheus.BuildFQName(namespace, "store", "volumes"), "Volumes whose files are on the node.", nil, nil),
	})
}

// ServerOption makes a gRPC server count its calls by method and code, under the names the
// go-grpc-middleware project uses (grpc_server_handled_total and others).
func (m *Metrics) ServerOption() grpc.ServerOption {
	return grpc.ChainUnaryInterceptor(m.calls.UnaryServerInterceptor())
}

// Initialize creates the counters of every method the server has, so that a method shows up
// with zero before its first call. Call it after the services are registered.
func (m *Metrics) Initialize(server *grpc.Server) { m.calls.InitializeMetrics(server) }

// Handler serves the metrics in the Prometheus exposition format. A metric that cannot be
// produced is logged and left out; the others are served.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.registry, promhttp.HandlerOpts{
		Registry:      m.registry,
		ErrorHandling: promhttp.ContinueOnError,
		ErrorLog:      slog.NewLogLogger(m.log.Handler(), slog.LevelError),
	})
}

// storeCollector reads the usage of the store when the metrics are collected.
type storeCollector struct {
	store   Usage
	volumes *prometheus.Desc
}

func (c *storeCollector) Describe(ch chan<- *prometheus.Desc) { ch <- c.volumes }

func (c *storeCollector) Collect(ch chan<- prometheus.Metric) {
	u, err := c.store.Usage()
	if err != nil {
		ch <- prometheus.NewInvalidMetric(c.volumes, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(c.volumes, prometheus.GaugeValue, float64(u.Volumes))
}
