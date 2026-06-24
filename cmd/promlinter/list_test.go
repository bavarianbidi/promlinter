package main

import (
	"go/token"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/yeya24/promlinter"
)

func TestLabel(t *testing.T) {
	fs := token.NewFileSet()

	metrics := promlinter.RunList(fs, findFiles([]string{"../../testdata/"}, fs), true)

	// Now we discover the 4 metrics from testpkg_metrics.go that use imported constants,
	// so we now have 15 metrics instead of 13.
	assert.Equal(t, 15, len(metrics))
	assert.Equal(t, []string{"namespace", "name"}, metrics[8].Labels())
	assert.Equal(t, []string{"namespace", "name", "const-label1", "const-label2"}, metrics[9].Labels())
	assert.Equal(t, []string{"namespace", "name"}, metrics[10].Labels())
}

func TestImportedConstants(t *testing.T) {
	fs := token.NewFileSet()

	metrics := promlinter.RunList(fs, findFiles([]string{"../../testdata/testpkg_metrics.go"}, fs), true)

	// We should find 4 metrics that use imported constants
	assert.Equal(t, 4, len(metrics))

	// Test 1: Metric with all imported constants in Namespace, Subsystem, Name
	// Expected: "test_imported_test_metric"
	assert.Equal(t, "test_imported_test_metric", *metrics[0].MetricFamily.Name)
	assert.Equal(t, "A test metric with imported constants", *metrics[0].MetricFamily.Help)
	// No labels for this metric
	labels := metrics[0].Labels()
	assert.Nil(t, labels)

	// Test 2: GaugeVec with imported constants in const labels and variable labels
	// Expected: "test_const_labels_metric" with labels "method,status,build,version,environment"
	assert.Equal(t, "test_const_labels_metric", *metrics[1].MetricFamily.Name)
	labels = metrics[1].Labels()
	assert.Contains(t, labels, "method")
	assert.Contains(t, labels, "status")
	assert.Contains(t, labels, "version")     // const label from imported constant
	assert.Contains(t, labels, "environment") // const label from imported constant
	assert.Contains(t, labels, "build")       // const label from imported constant

	// Test 3: Histogram with imported label name constants
	// Expected: "test_label_names_duration_seconds" with labels "version,environment"
	assert.Equal(t, "test_label_names_duration_seconds", *metrics[2].MetricFamily.Name)
	labels = metrics[2].Labels()
	assert.Contains(t, labels, "version")
	assert.Contains(t, labels, "environment")

	// Test 4: Counter with mixed string literals and imported constants
	// Expected: "test_mixed_total" with labels "method,environment,literal_label,build"
	assert.Equal(t, "test_mixed_total", *metrics[3].MetricFamily.Name)
	labels = metrics[3].Labels()
	assert.Contains(t, labels, "method")        // variable label (string literal)
	assert.Contains(t, labels, "environment")   // variable label (imported constant)
	assert.Contains(t, labels, "literal_label") // const label (string literal)
	assert.Contains(t, labels, "build")         // const label (imported constant)
}
