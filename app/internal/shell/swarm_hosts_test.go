package shell

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"apex/internal/swarm"
)

func TestSwarmHostInfoPrivacy(t *testing.T) {
	for _, protocol := range []string{"current", "legacy"} {
		t.Run(protocol, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct{ Method string }
				if json.NewDecoder(r.Body).Decode(&req) != nil {
					http.NotFound(w, r)
					return
				}
				switch req.Method {
				case "host.info":
					if protocol == "legacy" {
						fmt.Fprint(w, `{"error":{"code":-32601,"message":"method not found"}}`)
						return
					}
				case "ping":
				default:
					fmt.Fprint(w, `{"result":[]}`)
					return
				}
				token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
				fmt.Fprintf(w, `{"result":{"version":"ok","pid":7,"hostName":%q,"capabilities":["sleep",%q],
					"hardware":{"cpuModel":%q,"tags":["http://%s/advertised","PRIVATE-local"],"readyHarnesses":[%q]},
					"watchdog":{"pausedPools":{%q:"PRIVATE-local"},"reasons":[%q],
						"gpus":[{"name":"http://%s/local","driverVersion":%q}],
						"slots":[{"class":%q,"reason":%q,"pressure":%q}],
						"topProcesses":[{"name":"compile","command":"PRIVATE-args"},{"name":%q},{"name":"SECRET=PRIVATE-value"}]}}}`,
					token, token, token, r.Host, token, token, token, r.Host, token, token, token, token, token)
			}))
			t.Cleanup(srv.Close)
			dir := t.TempDir()
			local := swarm.DaemonInfo{URL: srv.URL + "/local", AdvertiseURL: srv.URL + "/advertised", Token: "PRIVATE-local"}
			if err := swarm.WriteDaemonInfo(dir, local); err != nil {
				t.Fatal(err)
			}
			s, em, _ := newHostTestService(t, dir)
			check := func(source string, h *swarm.HostInfo) {
				t.Helper()
				if h == nil || h.Version != "ok" || h.PID != 7 || h.Hardware == nil || h.Watchdog == nil || len(h.Capabilities) != 2 || h.Capabilities[0] != "sleep" {
					t.Fatalf("%s lost metadata: %+v", source, h)
				}
				if ps := h.Watchdog.TopProcesses; len(ps) != 3 || ps[0].Name != "compile" || ps[1].Name != "process" || ps[2].Name != "process" {
					t.Fatalf("%s processes: %+v", source, ps)
				}
				raw, err := json.Marshal(h)
				if err != nil || strings.Contains(string(raw), "PRIVATE") || strings.Contains(string(raw), srv.URL) || strings.Contains(string(raw), "command") {
					t.Fatalf("%s unsafe metadata: %s %v", source, raw, err)
				}
			}
			req := AddSwarmHostRequest{Name: "remote", URL: srv.URL + "/remote", Token: "PRIVATE-remote"}
			tested, err := s.TestHost(req)
			if err != nil {
				t.Fatal(err)
			}
			check("test", tested.HostInfo)
			added, err := s.AddHost(req)
			if err != nil || !added.Connected || added.Profile.URL != req.URL {
				t.Fatalf("add: %+v %v", added, err)
			}
			check("add", added.HostInfo)
			rows := s.ListHosts()
			if len(rows) != 2 {
				t.Fatalf("list: %+v", rows)
			}
			for _, row := range rows {
				check("list", row.HostInfo)
				h, err := s.GetHostInfo(row.Profile.ID)
				if err != nil {
					t.Fatal(err)
				}
				check("get", &h)
			}
			s.publishSwarmHosts()
			seen := map[string]bool{}
			for _, ev := range em.all() {
				if ev.name == EventSwarmHostsChanged {
					for _, row := range ev.data.([]SwarmHostStatus) {
						if row.HostInfo != nil {
							check("event", row.HostInfo)
							seen[row.Profile.ID] = true
						}
					}
				}
			}
			if !seen[localSwarmHostID] || !seen[added.Profile.ID] {
				t.Fatal("missing cached host change")
			}
		})
	}
}
