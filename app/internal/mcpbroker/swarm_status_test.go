package mcpbroker

import (
	"context"
	"encoding/json"
	"testing"
)

type swarmStatusBackend struct {
	fleetSelectTestBackend
	status SwarmStatusArgs
}

func (b *swarmStatusBackend) SwarmStatus(_ context.Context, _ string, args SwarmStatusArgs) (any, error) {
	b.status = args
	if args.SwarmID == "" {
		return []string{"one"}, nil
	}
	return map[string]string{"swarmId": args.SwarmID}, nil
}

func (*swarmStatusBackend) SwarmRead(context.Context, string, SwarmReadArgs) (any, error) {
	return map[string]any{"posts": []string{}, "count": 0}, nil
}

func TestSwarmStatusAndRead(t *testing.T) {
	backend := &swarmStatusBackend{}
	b := &Broker{backend: backend}
	list, e := b.dispatch(t.Context(), "root", "tools/list", nil)
	if e != nil {
		t.Fatal(e)
	}
	var props map[string]any
	for _, tool := range list.(map[string]any)["tools"].([]toolDefinition) {
		if tool.Name == ToolSwarmStatus {
			props = tool.InputSchema["properties"].(map[string]any)
		}
	}
	for _, key := range []string{"swarmId", "compact", "includePosts", "includeKilled", "postLimit"} {
		if props[key] == nil {
			t.Fatalf("missing %s", key)
		}
	}
	check := func(name, args, want string) {
		t.Helper()
		v, e := b.callTool(t.Context(), "root", name, []byte(args))
		if e != nil {
			t.Fatal(e)
		}
		res := v.(callToolResult)
		raw, err := json.Marshal(res.StructuredContent)
		if err != nil || res.IsError || string(raw) != want || res.Content[0].Text != want {
			t.Fatalf("%s: %+v, %v", name, res, err)
		}
	}
	check(ToolSwarmStatus, "{}", `{"swarms":["one"]}`)
	if backend.status.Compact != nil {
		t.Fatal("missing compact must not mean false")
	}
	check(ToolSwarmStatus, `{"swarmId":"one","compact":false,"includePosts":true,"includeKilled":true,"postLimit":2}`, `{"swarmId":"one"}`)
	if a := backend.status; a.Compact == nil || *a.Compact || !a.IncludePosts || !a.IncludeKilled || a.PostLimit != 2 {
		t.Fatalf("dropped options: %+v", a)
	}
	check(ToolSwarmRead, `{"swarmId":"one"}`, `{"count":0,"posts":[]}`)
}
