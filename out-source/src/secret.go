package main

// Encryption for saved portal passwords (e-way bill / e-invoice logins).
// Key: MB_SECRET_KEY (base64, 32 bytes) - set from Secret Manager on Cloud Run;
// on an office PC a random key is created once in secret.key next to the data folder.

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

var (
	keyOnce sync.Once
	keyVal  []byte
	keyErr  error
	keyDir  string // set by runServer: the data folder
)

func secretKey() ([]byte, error) {
	keyOnce.Do(func() {
		if v := strings.TrimSpace(os.Getenv("MB_SECRET_KEY")); v != "" {
			k, err := base64.StdEncoding.DecodeString(v)
			if err != nil || len(k) != 32 {
				keyErr = errors.New("MB_SECRET_KEY must be 32 bytes, base64")
				return
			}
			keyVal = k
			return
		}
		if cloudMode {
			keyErr = errors.New("saving portal passwords is not set up on this server (MB_SECRET_KEY missing - run deploy.sh again)")
			return
		}
		if keyDir == "" {
			keyErr = errors.New("data folder unknown")
			return
		}
		p := filepath.Join(filepath.Dir(keyDir), "secret.key")
		if b, err := os.ReadFile(p); err == nil {
			k, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(b)))
			if err == nil && len(k) == 32 {
				keyVal = k
				return
			}
		}
		k := make([]byte, 32)
		rand.Read(k)
		if err := os.WriteFile(p, []byte(base64.StdEncoding.EncodeToString(k)), 0o600); err != nil {
			keyErr = err
			return
		}
		keyVal = k
	})
	return keyVal, keyErr
}

func sealText(plain string) (string, error) {
	k, err := secretKey()
	if err != nil {
		return "", err
	}
	blk, _ := aes.NewCipher(k)
	g, _ := cipher.NewGCM(blk)
	n := make([]byte, g.NonceSize())
	rand.Read(n)
	return "v1:" + base64.StdEncoding.EncodeToString(g.Seal(n, n, []byte(plain), nil)), nil
}

func openText(sealed string) (string, error) {
	if sealed == "" {
		return "", nil
	}
	k, err := secretKey()
	if err != nil {
		return "", err
	}
	b, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(sealed, "v1:"))
	if err != nil {
		return "", errors.New("saved password is damaged - enter it again in the client")
	}
	blk, _ := aes.NewCipher(k)
	g, _ := cipher.NewGCM(blk)
	if len(b) < g.NonceSize() {
		return "", errors.New("saved password is damaged - enter it again in the client")
	}
	p, err := g.Open(nil, b[:g.NonceSize()], b[g.NonceSize():], nil)
	if err != nil {
		return "", errors.New("saved password cannot be read with this server's key - enter it again in the client")
	}
	return string(p), nil
}
