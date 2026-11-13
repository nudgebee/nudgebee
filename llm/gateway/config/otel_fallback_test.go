package config

import "testing"

func TestApplyOtelFallback(t *testing.T) {
	t.Run("shared keys fill unset trace and metric settings", func(t *testing.T) {
		c := Configuration{}
		applyOtelFallback(&c, "otlp", "collector:4317")
		if c.OtelTracesExporter != "otlp" || c.OtelMetricsExporter != "otlp" {
			t.Fatalf("exporters: traces=%q metrics=%q", c.OtelTracesExporter, c.OtelMetricsExporter)
		}
		if c.OtelExporterOtlpTracesEndpoint != "collector:4317" || c.OtelExporterOtlpMetricsEndpoint != "collector:4317" {
			t.Fatalf("endpoints: traces=%q metrics=%q", c.OtelExporterOtlpTracesEndpoint, c.OtelExporterOtlpMetricsEndpoint)
		}
	})
	t.Run("gateway-specific settings win", func(t *testing.T) {
		c := Configuration{
			OtelTracesExporter: "console", OtelMetricsExporter: "console",
			OtelExporterOtlpTracesEndpoint: "own:4317", OtelExporterOtlpMetricsEndpoint: "own:4317",
		}
		applyOtelFallback(&c, "otlp", "collector:4317")
		if c.OtelTracesExporter != "console" || c.OtelMetricsExporter != "console" ||
			c.OtelExporterOtlpTracesEndpoint != "own:4317" || c.OtelExporterOtlpMetricsEndpoint != "own:4317" {
			t.Fatalf("overrode explicit settings: %+v", c)
		}
	})
	t.Run("nothing set stays noop", func(t *testing.T) {
		c := Configuration{}
		applyOtelFallback(&c, "", "")
		if c.OtelTracesExporter != "" || c.OtelMetricsExporter != "" {
			t.Fatalf("exporters set without any key: %+v", c)
		}
	})
}
