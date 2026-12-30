package vault

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"apex/internal/privatefs"
)

// The privacy fixtures persist an unmodified store directly.
func (s *Store) saveEncryptedLocked() error {
	return s.saveEncrypted(privatefs.NewRetryBudget(context.Background()), s.records)
}

func TestVaultStoreFailedWritesKeepSnapshot(t *testing.T) {
	dir := t.TempDir()
	s, err := NewStore(dir, NewMemoryKeyProvider())
	if err != nil {
		t.Fatal(err)
	}
	in := CredentialInput{Name: "fixture", Kind: KindPassword, Username: "user", Domains: []string{"example.test"}, Password: "old"}
	before, err := s.Upsert(in)
	if err != nil {
		t.Fatal(err)
	}
	// A directory at the destination forces replacement to fail on every OS.
	path := filepath.Join(dir, vaultFilename)
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	in.ID, in.Password = before.ID, "new"
	if _, err := s.Upsert(in); err == nil {
		t.Fatal("update succeeded")
	}
	if err := s.Delete(before.ID); err == nil {
		t.Fatal("delete succeeded")
	}
	if _, err := ImportBrowserPasswordCSV(s, BrowserImportRequest{
		DuplicateMode: "update",
		CSVText:       "name,url,username,password\nfixture,https://example.test,user,new\nsecond,https://second.test,user,dummy\n",
	}); err == nil {
		t.Fatal("import succeeded")
	}
	if s.Status().CredentialCount != 1 || len(s.ListAudit(10)) != 0 {
		t.Fatal("failed import published records or a success audit")
	}
	if got, err := s.RevealForUI(before.ID); err != nil || got.Password != "old" || got.UpdatedAt != before.UpdatedAt {
		t.Fatal("failed write changed the committed record")
	}
}
