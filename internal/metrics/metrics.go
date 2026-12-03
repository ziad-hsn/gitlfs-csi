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

	"github.com/ziad-hsn/gitlfs-csi/internal/store"
)

// namespace starts the name of every metric of the driver itself.
const namespace = "gitlfs_csi"

// The values of the result label.
const (
	resultSuccess = "success"
	resultFailure = "failure"
)

// Metrics holds the driver's metrics and the registry they are in. A store reports its fetches
// to it, and a gRPC server its calls.
type Metrics struct {
	registry *prometheus.Registry
	log      *slog.Logger

	received prometheus.Counter
	objects  prometheus.Counter
	fetches  *prometheus.HistogramVec
	calls    *grpcprom.ServerMetrics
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
		received: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: "lfs", Name: "received_bytes_total",
			Help: "Bytes of LFS object content received from LFS servers and written to the store.",
		}),
		objects: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace, Subsystem: "lfs", Name: "downloaded_objects_total",
			Help: "LFS objects downloaded completely and verified.",
		}),
		fetches: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Namespace: namespace, Name: "fetch_duration_seconds",
			Help: "Time the fetch of one commit took, until its tree was complete or the fetch failed.",
			// 1 s to 4096 s: a commit of small files takes seconds, one of large models an hour.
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
		m.received, m.objects, m.fetches, m.calls, build,
		collectors.NewGoCollector(), collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
	} {
		if err := m.registry.Register(c); err != nil {
			return nil, err
		}
	}
	// Both results exist from the start, so the first failure is an increase and not a new series.
	m.fetches.WithLabelValues(resultSuccess)
	m.fetches.WithLabelValues(resultFailure)
	return m, nil
}

// Received counts content of LFS objects that has arrived.
func (m *Metrics) Received(bytes int) { m.received.Add(float64(bytes)) }

// Downloaded counts one LFS object that is complete.
func (m *Metrics) Downloaded() { m.objects.Inc() }

// FetchDone records how long the fetch of a commit took and whether it failed.
func (m *Metrics) FetchDone(took time.Duration, err error) {
	result := resultSuccess
	if err != nil {
		result = resultFailure
	}
	m.fetches.WithLabelValues(result).Observe(took.Seconds())
}

// Usage is the part of a store the metrics read.
type Usage interface {
	Usage() (store.Usage, error)
}

// WatchStore adds gauges for what a store holds. They are read from the store at every scrape.
func (m *Metrics) WatchStore(s Usage) error {
	gauge := func(name, help string) *prometheus.Desc {
		return prometheus.NewDesc(prometheus.BuildFQName(namespace, "store", name), help, nil, nil)
	}
	return m.registry.Register(&storeCollector{
		store:       s,
		objects:     gauge("objects", "LFS objects in the store."),
		objectBytes: gauge("object_bytes", "Sum of the sizes of the LFS objects in the store."),
		trees:       gauge("trees", "Complete trees in the store, one per repository and commit."),
		volumes:     gauge("volumes", "Volumes that keep a tree in the store."),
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

// storeCollector reads the usage of a store when the metrics are collected.
type storeCollector struct {
	store                                Usage
	objects, objectBytes, trees, volumes *prometheus.Desc
}

func (c *storeCollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- c.objects
	ch <- c.objectBytes
	ch <- c.trees
	ch <- c.volumes
}

func (c *storeCollector) Collect(ch chan<- prometheus.Metric) {
	u, err := c.store.Usage()
	if err != nil {
		for _, desc := range []*prometheus.Desc{c.objects, c.objectBytes, c.trees, c.volumes} {
			ch <- prometheus.NewInvalidMetric(desc, err)
		}
		return
	}
	for desc, value := range map[*prometheus.Desc]float64{
		c.objects:     float64(u.Objects),
		c.objectBytes: float64(u.ObjectBytes),
		c.trees:       float64(u.Trees),
		c.volumes:     float64(u.Volumes),
	} {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value)
	}
}
