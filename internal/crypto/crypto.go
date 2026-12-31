// Package crypto encrypts what model-hub holds for a short while: queued
// model requests and their results (AES-256-GCM).
//
// The key never lives in the database: it comes from MODELHUB_BODY_KEYS
// ("1:<base64>,2:<base64>"), the cluster secret. Every ciphertext records the
// key version that sealed it, so a new key can be added and everything
// rotated without downtime. The associated data
// binds a ciphertext to the row and field it belongs to, so it can't be
// copied into another row and still decrypt.
package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var (
	ErrNoKey     = errors.New("no key is configured (MODELHUB_BODY_KEYS); the request queue is off")
	ErrBadCipher = errors.New("this value can't be decrypted (wrong master key, or it belongs to another record)")
)

// Keyring holds the master keys by version; the highest version seals.
type Keyring struct {
	keys    map[int][]byte
	current int
}

// Parse reads "1:<b64>,2:<b64>". An empty string is a valid, empty keyring.
func Parse(spec string) (*Keyring, error) {
	k := &Keyring{keys: map[int][]byte{}}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		num, b64, ok := strings.Cut(part, ":")
		v, err := strconv.Atoi(num)
		if !ok || err != nil || v <= 0 {
			return nil, fmt.Errorf("master key entries must look like 1:<base64>")
		}
		key, err := base64.StdEncoding.DecodeString(b64)
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("master key %d must be 32 bytes, base64-encoded", v)
		}
		if _, dup := k.keys[v]; dup {
			return nil, fmt.Errorf("master key %d is listed twice", v)
		}
		k.keys[v] = key
		if v > k.current {
			k.current = v
		}
	}
	return k, nil
}

// NewKey returns a fresh random key, base64-encoded.
func NewKey() string {
	b := make([]byte, 32)
	rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func (k *Keyring) Configured() bool { return k != nil && k.current > 0 }

func gcm(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Seal encrypts plaintext for the record named by context, e.g.
// "ai_provider:3:api_key". Output: "v<version>.<base64(nonce|ciphertext)>".
//
// Bodies and results can be tens of megabytes, so this makes one copy to
// encrypt in place and the string it returns, and nothing else.
func (k *Keyring) Seal(context string, plaintext []byte) (string, error) {
	if !k.Configured() {
		return "", ErrNoKey
	}
	a, err := gcm(k.keys[k.current])
	if err != nil {
		return "", err
	}
	n := a.NonceSize()
	buf := make([]byte, n+len(plaintext), n+len(plaintext)+a.Overhead())
	if _, err := rand.Read(buf[:n]); err != nil {
		return "", err
	}
	copy(buf[n:], plaintext)
	sealed := a.Seal(buf[:n], buf[:n], buf[n:], []byte(context))

	prefix := "v" + strconv.Itoa(k.current) + "."
	var out strings.Builder
	out.Grow(len(prefix) + base64.StdEncoding.EncodedLen(len(sealed)))
	out.WriteString(prefix)
	enc := base64.NewEncoder(base64.StdEncoding, &out)
	enc.Write(sealed) // a strings.Builder never fails
	enc.Close()
	return out.String(), nil
}

// Open decrypts a value sealed for the same context.
func (k *Keyring) Open(context, sealed string) ([]byte, error) {
	if !k.Configured() {
		return nil, ErrNoKey
	}
	ver, body, ok := strings.Cut(sealed, ".")
	if !ok || !strings.HasPrefix(ver, "v") {
		return nil, ErrBadCipher
	}
	v, err := strconv.Atoi(ver[1:])
	key, known := k.keys[v]
	if err != nil || !known {
		return nil, fmt.Errorf("sealed with master key %d, which is not configured", v)
	}
	raw, err := base64.StdEncoding.DecodeString(body)
	if err != nil {
		return nil, ErrBadCipher
	}
	a, err := gcm(key)
	if err != nil {
		return nil, err
	}
	if len(raw) < a.NonceSize() {
		return nil, ErrBadCipher
	}
	nonce, ct := raw[:a.NonceSize()], raw[a.NonceSize():]
	pt, err := a.Open(ct[:0], nonce, ct, []byte(context)) // in place
	if err != nil {
		return nil, ErrBadCipher
	}
	return pt, nil
}

// Version reports which key sealed a value (0 if unreadable).
func Version(sealed string) int {
	ver, _, _ := strings.Cut(sealed, ".")
	v, _ := strconv.Atoi(strings.TrimPrefix(ver, "v"))
	return v
}

// Current is the version new values are sealed with.
func (k *Keyring) Current() int {
	if k == nil {
		return 0
	}
	return k.current
}
