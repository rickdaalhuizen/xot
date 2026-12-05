package vault_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/rickdaalhuizen/xot/internal/vault"
)

func load(t *testing.T, path string) *vault.Vault {
	t.Helper()
	v, err := vault.Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	return v
}

func TestLoadCreatesA256BitKeyFileWithMode0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.key")
	load(t, path)

	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != 32 {
		t.Errorf("key file holds %d bytes, want 32", info.Size())
	}
	if info.Mode().Perm() != 0o600 {
		t.Errorf("key file mode = %o, want 600", info.Mode().Perm())
	}
}

func TestSealedSecretOpensAfterReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.key")
	nonce, ciphertext := load(t, path).Seal([]byte("sk-test-secret"))

	got, err := load(t, path).Open(nonce, ciphertext)
	if err != nil {
		t.Fatalf("Open after reload: %v", err)
	}
	if string(got) != "sk-test-secret" {
		t.Errorf("Open = %q, want sk-test-secret", got)
	}
}

func TestSealOutputFitsTheCredentialsTable(t *testing.T) {
	v := load(t, filepath.Join(t.TempDir(), "vault.key"))

	nonce, ciphertext := v.Seal(nil)
	if len(nonce) != 12 {
		t.Errorf("nonce is %d bytes, the schema requires 12", len(nonce))
	}
	if len(ciphertext) < 16 {
		t.Errorf("ciphertext is %d bytes, the schema requires at least 16", len(ciphertext))
	}

	secret := []byte("sk-test-secret")
	_, sealed := v.Seal(secret)
	if bytes.Contains(sealed, secret) {
		t.Error("ciphertext contains the plaintext")
	}
	other, _ := v.Seal(secret)
	if bytes.Equal(nonce, other) {
		t.Error("two seals used the same nonce")
	}
}

func TestOpenRejectsTamperedCiphertextAndAnotherKey(t *testing.T) {
	dir := t.TempDir()
	v := load(t, filepath.Join(dir, "vault.key"))
	nonce, ciphertext := v.Seal([]byte("sk-test-secret"))

	tampered := bytes.Clone(ciphertext)
	tampered[0] ^= 1
	if _, err := v.Open(nonce, tampered); err == nil {
		t.Error("Open accepted a tampered ciphertext")
	}
	if _, err := load(t, filepath.Join(dir, "other.key")).Open(nonce, ciphertext); err == nil {
		t.Error("Open accepted a ciphertext sealed with another key")
	}
}

func TestLoadRejectsAKeyFileOfTheWrongSize(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vault.key")
	if err := os.WriteFile(path, make([]byte, 16), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := vault.Load(path); err == nil {
		t.Error("Load accepted a 16-byte key file")
	}
}
