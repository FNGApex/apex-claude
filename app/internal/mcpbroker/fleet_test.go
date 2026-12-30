package mcpbroker

import (
	"context"
	"slices"
	"strings"
	"testing"
)

type fleetBackend struct{ Backend }

func (*fleetBackend) FleetTelemetryEnabled(id string) bool { return id == "root" }
func (*fleetBackend) FleetTelemetry(context.Context, string) (any, error) {
	return map[string]any{"hosts": []string{}}, nil
}

type fleetSelectTestBackend struct {
	fleetBackend
	lastSelectArgs FleetSelectHostArgs
	lastStartArgs  SwarmStartArgs
}

func (b *fleetSelectTestBackend) FleetSelectHost(_ context.Context, _ string, args FleetSelectHostArgs) (any, error) {
	b.lastSelectArgs = args
	return map[string]any{
		"selectedHostId":   "host-linux",
		"selectedHostName": "linux-box",
		"workloadClass":    args.WorkloadClass,
		"score":            175.5,
		"reason":           "selected linux-box",
		"fallbackUsed":     false,
		"candidates":       []map[string]any{},
	}, nil
}

func (*fleetSelectTestBackend) SwarmQuotaEnabled() bool { return true }
func (b *fleetSelectTestBackend) SwarmStart(_ context.Context, _ string, args SwarmStartArgs) (any, error) {
	b.lastStartArgs = args
	return map[string]any{"swarmId": "swarm-1", "title": args.Title}, nil
}
func (*fleetSelectTestBackend) SwarmRequest(context.Context, string, SwarmRequestArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) SwarmStatus(context.Context, string, SwarmStatusArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) SwarmPost(context.Context, string, SwarmPostArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) SwarmRead(context.Context, string, SwarmReadArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) SwarmConclude(context.Context, string, SwarmConcludeArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) QuotaStatus(context.Context, string) (any, error) { return nil, nil }
func (*fleetSelectTestBackend) QuotaSelect(context.Context, string, QuotaSelectArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) ReflectionList(context.Context, string, ReflectionFilterArgs) (any, error) {
	return nil, nil
}
func (*fleetSelectTestBackend) ReflectionDigest(context.Context, string, ReflectionFilterArgs) (any, error) {
	return nil, nil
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
			if tool.Name == ToolFleetSelectHost {
				t.Fatalf("minimal FleetBackend without FleetSelectBackend should not advertise %s", ToolFleetSelectHost)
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

func TestFleetSelectHostAndSwarmStartSchema(t *testing.T) {
	backend := &fleetSelectTestBackend{}
	b := &Broker{backend: backend}

	// Visibility: root sees fleet_select_host; child does not. Also verify NO bundle tools exist.
	for _, id := range []string{"root", "child"} {
		res, rpcErr := b.dispatch(t.Context(), id, "tools/list", nil)
		if rpcErr != nil {
			t.Fatal(rpcErr)
		}
		tools := res.(map[string]any)["tools"].([]toolDefinition)
		var selectDef, startDef *toolDefinition
		for i := range tools {
			name := tools[i].Name
			if strings.Contains(strings.ToLower(name), "bundle") {
				t.Fatalf("unexpected bundle tool exposed in MCP tools/list: %s", name)
			}
			switch name {
			case ToolFleetSelectHost:
				selectDef = &tools[i]
			case ToolSwarmStart:
				startDef = &tools[i]
			}
		}
		if (selectDef != nil) != (id == "root") {
			t.Fatalf("caller %s: fleet_select_host listed=%v, want %v", id, selectDef != nil, id == "root")
		}
		if id == "root" {
			if selectDef.InputSchema["additionalProperties"] != false {
				t.Fatalf("fleet_select_host must set additionalProperties=false")
			}
			props := selectDef.InputSchema["properties"].(map[string]any)
			for _, field := range []string{"workloadClass", "requiredHarness", "minRamFreeGb", "minVramFreeMb", "requiredTags", "preferredTags", "excludeHostIds", "allowLocalFallback"} {
				if _, ok := props[field]; !ok {
					t.Fatalf("fleet_select_host schema missing property %q", field)
				}
			}
			if startDef == nil {
				t.Fatal("missing swarm_start in tools/list")
			}
			startProps := startDef.InputSchema["properties"].(map[string]any)
			hp, ok := startProps["hostPolicy"].(map[string]any)
			if !ok || !slices.Equal(hp["enum"].([]string), []string{"local", "auto"}) {
				t.Fatalf("unexpected swarm_start hostPolicy schema: %+v", startProps["hostPolicy"])
			}
			wc, ok := startProps["workloadClass"].(map[string]any)
			if !ok || !slices.Equal(wc["enum"].([]string), []string{"linux_dev", "cpu_heavy", "ram_heavy", "gpu_cuda", "general", "windows_only"}) {
				t.Fatalf("unexpected swarm_start workloadClass schema: %+v", startProps["workloadClass"])
			}
		}
	}

	// Child cannot call fleet_select_host.
	if _, rpcErr := b.callTool(t.Context(), "child", ToolFleetSelectHost, []byte(`{"workloadClass":"linux_dev"}`)); rpcErr == nil {
		t.Fatal("expected child caller to be rejected for fleet_select_host")
	}

	// Root can call fleet_select_host with valid args.
	val, rpcErr := b.callTool(t.Context(), "root", ToolFleetSelectHost, []byte(`{"workloadClass":"gpu_cuda","requiredHarness":"claude","minRamFreeGb":16,"minVramFreeMb":8192,"requiredTags":["cuda"],"preferredTags":["fast"],"excludeHostIds":["h9"],"allowLocalFallback":false}`))
	if rpcErr != nil {
		t.Fatalf("fleet_select_host failed: %+v", rpcErr)
	}
	res := val.(callToolResult)
	if res.IsError || res.StructuredContent == nil {
		t.Fatalf("unexpected fleet_select_host result: %+v", res)
	}
	if backend.lastSelectArgs.WorkloadClass != "gpu_cuda" ||
		backend.lastSelectArgs.RequiredHarness != "claude" ||
		backend.lastSelectArgs.MinRAMFreeGB != 16 ||
		backend.lastSelectArgs.MinVRAMFreeMB != 8192 ||
		backend.lastSelectArgs.AllowLocalFallback == nil || *backend.lastSelectArgs.AllowLocalFallback {
		t.Fatalf("unexpected decoded FleetSelectHostArgs: %+v", backend.lastSelectArgs)
	}

	// Unknown args on fleet_select_host rejected strictly.
	if _, rpcErr := b.callTool(t.Context(), "root", ToolFleetSelectHost, []byte(`{"workloadClass":"general","unknownField":1}`)); rpcErr == nil {
		t.Fatal("expected unknown field on fleet_select_host to be rejected")
	}

	// swarm_start accepts hostPolicy & workloadClass and rejects unknown args.
	startVal, rpcErr := b.callTool(t.Context(), "root", ToolSwarmStart, []byte(`{"title":"Auto Fleet","hostPolicy":"auto","workloadClass":"cpu_heavy"}`))
	if rpcErr != nil {
		t.Fatalf("swarm_start failed: %+v", rpcErr)
	}
	if startVal.(callToolResult).IsError {
		t.Fatalf("unexpected swarm_start error: %+v", startVal)
	}
	if backend.lastStartArgs.HostPolicy != "auto" || backend.lastStartArgs.WorkloadClass != "cpu_heavy" {
		t.Fatalf("unexpected decoded SwarmStartArgs: %+v", backend.lastStartArgs)
	}
	if _, rpcErr := b.callTool(t.Context(), "root", ToolSwarmStart, []byte(`{"title":"Bad","extraArg":true}`)); rpcErr == nil {
		t.Fatal("expected unknown field on swarm_start to be rejected")
	}
}
