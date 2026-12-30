package shell

import (
	"context"
	"os"
	"testing"
	"testing/synctest"
)

// Existing lifetime tests seed a delivery directly under secretMu.
func (s *ParityService) deliverSecretLocked(thread, value string) (SecretDeliveryResult, error) {
	p := &pendingSecretReq{ctx: context.Background(), req: SecretRequest{ThreadID: thread}}
	s.pendingSecrets[p.req.ID] = p
	defer delete(s.pendingSecrets, p.req.ID)
	file, err := s.createSecret(p.ctx, value)
	s.finishSecretLocked(p, file, err)
	return p.result, p.err
}

type secretOutcome struct {
	result SecretDeliveryResult
	err    error
}

func queueTestSecret(ctx context.Context, s *ParityService, id, thread string) <-chan secretOutcome {
	done := make(chan secretOutcome, 1)
	go func() {
		result, err := s.RequestSecret(ctx, SecretRequest{ID: id, ThreadID: thread})
		done <- secretOutcome{result, err}
	}()
	synctest.Wait()
	return done
}

func checkSecretDirEmpty(t *testing.T, s *ParityService) {
	t.Helper()
	synctest.Wait()
	files, err := os.ReadDir(s.secretDir())
	if err != nil || len(files) != 0 || len(s.ephemeralFiles) != 0 || len(s.ListPendingSecrets()) != 0 {
		t.Fatal("secret file, companion or request survived cleanup")
	}
}

func TestSecretCreationReissuedID(t *testing.T) {
	dir := t.TempDir()
	synctest.Test(t, func(t *testing.T) {
		s := NewParityService(dir, nil, nil)
		defer s.Shutdown()
		old := queueTestSecret(t.Context(), s, "same", "one")
		p := s.pendingSecrets["same"]
		// Pause after successful creation but before the writer reacquires
		// secretMu. Reuse both IDs in the replacement session.
		file, err := s.createSecret(p.ctx, "FAKE")
		if err != nil {
			t.Fatal("failed to create test delivery")
		}
		s.endSecrets("one", false, nil)
		if out := <-old; out.err != errParityClosed || out.result != (SecretDeliveryResult{}) {
			t.Fatal("retired prompt returned a result")
		}
		next := queueTestSecret(t.Context(), s, "same", "one")
		s.secretMu.Lock()
		current := s.finishSecretLocked(p, file, nil)
		s.secretMu.Unlock()
		if current || p.err != errParityClosed || p.result != (SecretDeliveryResult{}) {
			t.Fatal("stale writer completed a retired request")
		}
		checkSecretExists(t, file.Path(), false)
		if err := s.SubmitSecret("same", "NEW"); err != nil {
			t.Fatal("stale writer prevented replacement approval")
		}
		out := <-next
		data, err := os.ReadFile(out.result.FilePath)
		if out.err != nil || !out.result.Approved || err != nil || string(data) != "NEW" {
			t.Fatal("replacement delivery lost or stale")
		}
		s.Shutdown()
		checkSecretDirEmpty(t, s)
	})
}
