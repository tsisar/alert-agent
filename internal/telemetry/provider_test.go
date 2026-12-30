package telemetry

import (
	"context"
	"testing"
)

func TestInvalidEndpoint(t *testing.T) {
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	for _, endpoint := range []string{"", "missing-scheme:4318", "https://user:secret@example.org", "grpc://localhost:4317"} {
		t.Setenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT", endpoint)
		if _, err := NewProvider(context.Background()); err == nil {
			t.Error("invalid trace endpoint accepted")
		}
	}
}
