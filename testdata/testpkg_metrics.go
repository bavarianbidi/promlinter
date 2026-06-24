package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	"github.com/yeya24/promlinter/testdata/testpkg"
)

var (
	// Metric with all imported constants in Namespace, Subsystem, Name
	ImportedNamespaceMetric = prometheus.NewGauge(prometheus.GaugeOpts{
		Namespace: testpkg.MetricNamespace,
		Subsystem: testpkg.MetricSubsystem,
		Name:      testpkg.MetricName,
		Help:      testpkg.MetricHelp,
	})

	// GaugeVec with imported constants in labels and const labels
	ImportedConstLabelsMetric = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: testpkg.MetricNamespace,
		Subsystem: "const_labels",
		Name:      "metric",
		Help:      "Metric with imported const labels",
		ConstLabels: prometheus.Labels{
			testpkg.VersionLabel:     testpkg.Version,
			testpkg.EnvironmentLabel: testpkg.Environment,
			testpkg.BuildLabel:       testpkg.BuildInfo,
		},
	}, []string{"method", "status"})

	// Histogram with imported label name constants
	ImportedLabelNamesMetric = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: testpkg.MetricNamespace,
		Subsystem: "label_names",
		Name:      "duration_seconds",
		Help:      "Duration with imported label names",
	}, []string{testpkg.VersionLabel, testpkg.EnvironmentLabel})

	// Counter with mixed string literals and imported constants
	MixedImportedMetric = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: testpkg.MetricNamespace,
		Subsystem: "mixed",
		Name:      "total",
		Help:      "Counter with mixed labels",
		ConstLabels: prometheus.Labels{
			"literal_label":   "literal_value",
			testpkg.BuildLabel: testpkg.BuildInfo,
		},
	}, []string{"method", testpkg.EnvironmentLabel})
)
