package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
)

const keyBytes = 32

type Vault struct {
	aead cipher.AEAD
}

func Load(keyPath string) (*Vault, error) {
	key, err := os.ReadFile(keyPath)
	if errors.Is(err, fs.ErrNotExist) {
		key = make([]byte, keyBytes)
		rand.Read(key)
		err = os.WriteFile(keyPath, key, 0o600)
	}
	if err != nil {
		return nil, err
	}
	if len(key) != keyBytes {
		return nil, fmt.Errorf("vault: %s holds %d bytes, want %d", keyPath, len(key), keyBytes)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Vault{aead}, nil
}

func (v *Vault) Seal(plaintext []byte) (nonce, ciphertext []byte) {
	nonce = make([]byte, v.aead.NonceSize())
	rand.Read(nonce)
	return nonce, v.aead.Seal(nil, nonce, plaintext, nil)
}

func (v *Vault) Open(nonce, ciphertext []byte) ([]byte, error) {
	return v.aead.Open(nil, nonce, ciphertext, nil)
}
