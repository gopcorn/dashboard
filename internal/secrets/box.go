// Package secrets encrypts the credentials that the dashboard keeps in its database.
package secrets

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
)

// Box seals and opens small secrets with AES-256-GCM.
type Box struct{ aead cipher.AEAD }

// ParseKey reads a 32 byte key written as 64 hex characters or as base64.
func ParseKey(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if b, err := hex.DecodeString(s); err == nil && len(b) == 32 {
		return b, nil
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, errors.New("the key must be 32 bytes, written as 64 hex characters or as base64 (try: openssl rand -hex 32)")
}

// New makes a Box from a 32 byte key.
func New(key []byte) (*Box, error) {
	if len(key) != 32 {
		return nil, errors.New("the key must be 32 bytes")
	}
	blk, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(blk)
	if err != nil {
		return nil, err
	}
	return &Box{aead}, nil
}

// Seal returns nonce followed by the ciphertext. ad is bound to it: Open needs the same ad.
func (b *Box) Seal(plain []byte, ad string) []byte {
	nonce := make([]byte, b.aead.NonceSize())
	_, _ = rand.Read(nonce)
	return b.aead.Seal(nonce, nonce, plain, []byte(ad))
}

// Open reverses Seal.
func (b *Box) Open(data []byte, ad string) ([]byte, error) {
	n := b.aead.NonceSize()
	if len(data) < n+b.aead.Overhead() {
		return nil, errors.New("sealed value is too short")
	}
	return b.aead.Open(nil, data[:n], data[n:], []byte(ad))
}
