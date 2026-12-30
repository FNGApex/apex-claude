package shell

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"apex/app/internal/mcpbroker"
)

func testSecretPath(t *testing.T, s *ParityService, thread string) string {
	t.Helper()
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	result, err := s.deliverSecretLocked(thread, "FAKE")
	if err != nil {
		t.Fatal(err)
	}
	return result.FilePath
}

func checkSecretExists(t *testing.T, path string, want bool) {
	t.Helper()
	_, err := os.Stat(path)
	if want && err != nil || !want && !os.IsNotExist(err) {
		t.Fatal("unexpected secret file lifetime")
	}
}

func TestSecretTTLAndShutdownRetry(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := NewParityService(dir, nil, nil)
		defer s.Shutdown()
		path := testSecretPath(t, s, "first")
		var reader *os.File
		if runtime.GOOS != "windows" {
			var err error
			reader, err = os.Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
		}
		time.Sleep(15*time.Minute - time.Second)
		checkSecretExists(t, path, true)
		time.Sleep(time.Second)
		synctest.Wait()
		checkSecretExists(t, path, false)
		if reader != nil {
			if info, err := reader.Stat(); err != nil || info.Size() != 0 {
				t.Fatal("open reader retained expired secret")
			}
			return
		}
		path = testSecretPath(t, s, "next")
		f, err := os.Open(path)
		if err != nil {
			t.Fatal("cannot hold reader")
		}
		s.Shutdown()
		checkSecretExists(t, path, true)
		if info, err := f.Stat(); err != nil || info.Size() != 0 {
			t.Fatal("locked file retained secret")
		}
		f.Close()
		time.Sleep(time.Second)
		synctest.Wait()
		checkSecretExists(t, path, false)
	})
}

func TestSecretServiceContextCancelled(t *testing.T) {
	s := NewParityService(t.TempDir(), nil, nil)
	defer s.Shutdown()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	path := testSecretPath(t, s, "one")
	done := make(chan error, 1)
	go func() {
		_, err := s.RequestSecret(t.Context(), SecretRequest{ThreadID: "one"})
		done <- err
	}()
	waitForPendingSecret(t, s, 1)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, errParityClosed) {
			t.Fatal("pending prompt survived context cancellation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("service cancellation blocked")
	}
	checkSecretExists(t, path, false)
}

func TestSecretStartupSweep(t *testing.T) {
	dir := t.TempDir()
	s := NewParityService(dir, nil, nil)
	defer s.Shutdown()
	live := testSecretPath(t, s, "one")
	stale := filepath.Join(s.secretDir(), "secret-v2-"+strings.Repeat("A", 26)+".tmp")
	if err := os.WriteFile(stale, []byte("FAKE"), 0600); err != nil {
		t.Fatal(err)
	}
	next := NewParityService(dir, nil, nil)
	next.Shutdown()
	checkSecretExists(t, live, true)
	checkSecretExists(t, stale, false)
}

func TestSecretSessionEnd(t *testing.T) {
	for _, action := range []string{"close", "stop", "revoke", "notify", "replace", "shutdown"} {
		t.Run(action, func(t *testing.T) {
			s := NewParityService(t.TempDir(), nil, nil)
			defer s.Shutdown()
			m := NewSessionManager(&fakeEmitter{}, nil)
			m.SetParityService(s)
			th := m.newThread("one", "", "")
			m.threads[th.id] = th
			m.order = []*thread{th}
			if action == "replace" {
				if err := m.StartMCPBroker(); err != nil {
					t.Fatal(err)
				}
				defer m.broker.Close()
				if _, err := m.issueMCPServer(th.id); err != nil {
					t.Fatal(err)
				}
			}
			path := testSecretPath(t, s, th.id)
			other := testSecretPath(t, s, "two")
			done := make(chan error, 1)
			go func() {
				_, err := s.RequestSecret(t.Context(), SecretRequest{ThreadID: th.id})
				done <- err
			}()
			req := waitForPendingSecret(t, s, 1)[0]
			var err error
			switch action {
			case "close":
				err = m.CloseThread(th.id)
			case "stop":
				err = m.StopThread(th.id)
			case "revoke":
				m.revokeMCPToken(th.id)
			case "notify":
				m.notifyThreadClosed(th.id)
			case "replace":
				_, err = m.issueMCPServer(th.id)
			case "shutdown":
				m.Shutdown()
			}
			if err != nil {
				t.Fatal(err)
			}
			checkSecretExists(t, path, false)
			checkSecretExists(t, other, action != "shutdown")
			if len(s.ListPendingSecrets()) != 0 || !errors.Is(s.SubmitSecret(req.ID, "FAKE"), errSecretNotFound) {
				t.Fatal("late approval accepted")
			}
			if <-done == nil {
				t.Fatal("request survived session end")
			}
		})
	}
}

type secretPromptHook func(SecretRequest)

func (hook secretPromptHook) Emit(name string, payload any) {
	if name == EventSecretRequestChanged {
		if requests := payload.([]SecretRequest); len(requests) > 0 {
			hook(requests[0])
		}
	}
}

func TestSecretCancelledAfterApproval(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var s *ParityService
	hook := secretPromptHook(func(req SecretRequest) {
		if err := s.SubmitSecret(req.ID, "FAKE"); err != nil {
			t.Fatal(err)
		}
		cancel() // delivery queued but the requester has not resumed yet
	})
	s = NewParityService(t.TempDir(), hook, nil)
	defer s.Shutdown()
	result, err := s.RequestSecret(ctx, SecretRequest{})
	if result != (SecretDeliveryResult{}) || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled path returned")
	}
	files, err := os.ReadDir(s.secretDir())
	if err != nil || len(files) != 0 {
		t.Fatal("undelivered file retained")
	}
}

func TestSecretProtectionFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ephemeralSecretsDirName)
	if err := os.WriteFile(path, []byte("unchanged"), 0600); err != nil {
		t.Fatal(err)
	}
	var s *ParityService
	hook := secretPromptHook(func(req SecretRequest) {
		if err := s.SubmitSecret(req.ID, "FAKE"); err != errSecretProtection {
			t.Fatal("expected fixed submission error")
		}
	})
	s = NewParityService(dir, hook, nil)
	defer s.Shutdown()
	if result, err := s.RequestSecret(t.Context(), SecretRequest{}); err != errSecretProtection || result != (SecretDeliveryResult{}) {
		t.Fatal("expected fixed delivery error")
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "unchanged" {
		t.Fatal("invalid parent changed")
	}
}

type delayedSecretBackend struct {
	*SessionManager
	arrived chan context.Context
	resume  chan struct{}
	result  chan error
}

func (d *delayedSecretBackend) RequestSecret(ctx context.Context, id string, args mcpbroker.RequestSecretArgs) (any, error) {
	d.arrived <- ctx
	select {
	case <-d.resume:
	case <-ctx.Done():
	}
	res, err := d.SessionManager.RequestSecret(ctx, id, args)
	d.result <- err
	return res, err
}

func TestSecretStaleAuthenticatedPost(t *testing.T) {
	s := NewParityService(t.TempDir(), nil, nil)
	defer s.Shutdown()
	m := &SessionManager{}
	m.SetParityService(s)
	backend := &delayedSecretBackend{m, make(chan context.Context, 1), make(chan struct{}), make(chan error, 1)}
	b, err := mcpbroker.Start(backend)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	m.broker = b
	server, err := m.issueMCPServer("one")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, b.URL(), strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"request_secret","arguments":{"label":"fake"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	auth := server.Headers[0].Value
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	go func() {
		resp, err := http.DefaultClient.Do(req)
		if err == nil {
			resp.Body.Close()
		}
	}()
	select {
	case call := <-backend.arrived:
		if !mcpbroker.SecretSessionValid(call, "one") || strings.Contains(fmt.Sprint(call), strings.TrimPrefix(auth, "Bearer ")) {
			t.Fatal("invalid session context")
		}
	case <-ctx.Done():
		t.Fatal("POST did not reach backend")
	}
	m.revokeMCPToken("one")
	if _, err := m.issueMCPServer("one"); err != nil {
		t.Fatal(err)
	}
	close(backend.resume)
	select {
	case err := <-backend.result:
		if !errors.Is(err, context.Canceled) || len(s.ListPendingSecrets()) != 0 {
			t.Fatal("stale session reached prompt queue")
		}
	case <-ctx.Done():
		t.Fatal("stale session blocked")
	}
}
