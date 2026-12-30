package shell

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"apex/app/internal/acp"
	"apex/app/internal/acp/acptest"
	"apex/app/internal/envexec"
)

func TestParityServiceRelativeSecretDir(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	dir := filepath.Join(root, "state", ephemeralSecretsDirName)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(dir, "secret-v2-"+strings.Repeat("B", 26)+".tmp")
	if err := os.WriteFile(stale, []byte("FAKE"), 0600); err != nil {
		t.Fatal(err)
	}
	s := NewParityService("state", nil, nil)
	defer s.Shutdown()
	checkSecretExists(t, stale, false)
	t.Chdir(t.TempDir())
	path := testSecretPath(t, s, "one")
	if filepath.Dir(path) != dir {
		t.Fatal("relative state directory changed after construction")
	}
	checkSecretExists(t, path, true)
}

func checkGenerationToken(t *testing.T, server *acp.McpServer, want int) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL,
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", server.Headers[0].Value)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != want {
		t.Fatalf("broker status %d, want %d", resp.StatusCode, want)
	}
}

type generationEmitter struct{ th *thread }

func (e generationEmitter) Emit(name string, payload any) {
	if name == EventSecretRequestChanged && len(payload.([]SecretRequest)) == 0 {
		e.th.Stop() // Re-enter teardown synchronously from endSecrets.
	}
}

func TestMCPGeneration(t *testing.T) {
	for _, phase := range []string{"initialize", "finish", "failed-start", "stop", "watch"} {
		t.Run(phase, func(t *testing.T) {
			s := NewParityService(t.TempDir(), nil, nil)
			defer s.Shutdown()
			m := NewSessionManager(&fakeEmitter{}, nil)
			m.SetParityService(s)
			if err := m.StartMCPBroker(); err != nil {
				t.Fatal(err)
			}
			defer m.broker.Close()
			th := m.newThread("one", "", "")
			s.emitter = generationEmitter{th}
			fake, _ := newTestThread(t)
			th.dir, th.lookup = fake.dir, fake.lookup
			th.branch = func(string) string { return "" }
			defer th.Stop()

			plan, err := th.begin(StartSessionRequest{})
			if err != nil {
				t.Fatal(err)
			}
			defer plan.cancel()
			arrived, resume := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(resume) })
			defer release()
			pause := func() { close(arrived); <-resume }
			change := th.brokerMCP
			var replacement *acp.McpServer
			th.brokerMCP = func(gen uint64, issue bool) (*acp.McpServer, error) {
				if phase == "initialize" && issue && gen == plan.gen {
					pause() // Initialize returned, token not issued yet.
				}
				if (phase == "failed-start" || phase == "stop" || phase == "watch") && !issue && gen == plan.gen+1 {
					pause() // State transition committed, cleanup still outstanding.
				}
				srv, err := change(gen, issue)
				if issue && gen > plan.gen {
					replacement = srv
				}
				return srv, err
			}
			if phase == "finish" {
				th.prepareLaunch = func(_ context.Context, cfg acp.AgentConfig, cwd string) (envexec.LaunchSpec, error) {
					return envexec.LaunchSpec{AgentConfig: cfg, EnvTarget: "ssh", GuestWorkDir: cwd, MCPForwarded: true}, nil
				}
				th.remoteBranch = func(context.Context, string) string {
					pause() // session/new succeeded, finish has not published the session.
					return ""
				}
			}
			done := make(chan error, 1)
			go func() {
				switch phase {
				case "watch":
					client, err := acp.Start(plan.cfg, plan.cwd, &sessionHandler{t: th, gen: plan.gen})
					if err != nil {
						done <- err
						return
					}
					defer client.Close()
					_, _ = client.Prompt(plan.ctx, acptest.SessionID, []acp.ContentBlock{acp.TextBlock(acptest.PromptCrash)})
					th.watch(plan.gen, client)
					done <- nil
				case "failed-start":
					done <- th.failStart(plan, nil, errors.New("test failure"))
				case "stop":
					th.Stop()
					done <- nil
				default:
					_, err := th.finish(plan)
					done <- err
				}
			}()
			select {
			case <-arrived:
			case err := <-done:
				t.Fatalf("old generation ended before pause (%v)", err)
			case <-time.After(10 * time.Second):
				t.Fatal("old generation did not reach pause")
			}
			if phase == "initialize" || phase == "finish" {
				th.Stop()
				if _, err := change(plan.gen, true); !errors.Is(err, ErrStartAborted) {
					t.Fatal("late issue accepted after stop")
				}
			}
			th.prepareLaunch = nil
			startTest(t, th)
			if replacement == nil {
				t.Fatal("missing replacement descriptor")
			}
			path := testSecretPath(t, s, th.id)
			prompt := make(chan error, 1)
			go func() {
				_, err := s.RequestSecret(t.Context(), SecretRequest{ThreadID: th.id})
				prompt <- err
			}()
			req := waitForPendingSecret(t, s, 1)[0]
			release()
			select {
			case err := <-done:
				if (phase == "finish" || phase == "initialize") && !errors.Is(err, ErrStartAborted) {
					t.Fatalf("stale start returned %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("old generation blocked")
			}
			checkGenerationToken(t, replacement, http.StatusOK)
			checkSecretExists(t, path, true)
			if pending := s.ListPendingSecrets(); len(pending) != 1 || pending[0].ID != req.ID {
				t.Fatal("stale cleanup cancelled replacement prompt")
			}
			stopped := make(chan struct{})
			go func() { th.Stop(); close(stopped) }()
			select {
			case <-stopped:
			case <-time.After(10 * time.Second):
				t.Fatal("secret notification blocked reentrant Stop")
			}
			checkGenerationToken(t, replacement, http.StatusUnauthorized)
			checkSecretExists(t, path, false)
			if !errors.Is(<-prompt, errParityClosed) {
				t.Fatal("current teardown did not cancel prompt")
			}
		})
	}
}
