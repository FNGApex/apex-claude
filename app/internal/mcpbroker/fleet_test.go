package mcpbroker

import (
	"context"
	"testing"
)

type fleetBackend struct{ Backend }

func (*fleetBackend) FleetTelemetryEnabled(id string) bool { return id == "root" }
func (*fleetBackend) FleetTelemetry(context.Context, string) (any, error) {
	return map[string]any{"hosts": []string{}}, nil
}

func TestFleetTelemetryVisibility(t *testing.T) {
	b := &Broker{backend: &fleetBackend{}}
	for _, id := range []string{"root", "child"} {
		res, e := b.dispatch(t.Context(), id, "tools/list", nil)
		if e != nil {
			t.Fatal(e)
		}
		listed := false
		for _, tool := range res.(map[string]any)["tools"].([]toolDefinition) {
			if tool.Name == ToolFleetTelemetry {
				listed = true
			}
		}
		value, e := b.callTool(t.Context(), id, ToolFleetTelemetry, nil)
		if listed != (id == "root") || (e == nil) != listed {
			t.Fatalf("caller %s listed %v error %v", id, listed, e)
		}
		if listed && value.(callToolResult).StructuredContent == nil {
			t.Fatal("missing structured telemetry")
		}
	}
	if _, e := b.callTool(t.Context(), "root", ToolFleetTelemetry, []byte(`{"write":true}`)); e == nil {
		t.Fatal("unexpected arguments accepted")
	}
}
