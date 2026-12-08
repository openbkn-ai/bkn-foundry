package crypto

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// gcmPrefix marks ciphertext written as AES-256-GCM: "v2:" + base64(nonce ||
// sealed). Ciphertext with no prefix is the legacy CFB format. A prefix of any
// other version is rejected, so a value written by a newer build is never read
// as legacy ciphertext.
const gcmPrefix = "v2:"

type AESCrypto struct {
	key []byte
}

func NewAESCrypto(key string) (*AESCrypto, error) {
	keyBytes := []byte(key)
	if len(keyBytes) != 32 {
		return nil, fmt.Errorf("AES key must be 32 bytes for AES-256")
	}
	return &AESCrypto{key: keyBytes}, nil
}

// Encrypt always writes the authenticated v2 (GCM) format.
func (c *AESCrypto) Encrypt(plaintext string) (string, error) {
	aead, err := c.gcm()
	if err != nil {
		return "", err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	sealed := aead.Seal(nonce, nonce, []byte(plaintext), nil)
	return gcmPrefix + base64.StdEncoding.EncodeToString(sealed), nil
}

// Decrypt reads the v2 format and, for credentials stored before it, the
// legacy unprefixed CFB format.
func (c *AESCrypto) Decrypt(ciphertext string) (string, error) {
	if encoded, ok := strings.CutPrefix(ciphertext, gcmPrefix); ok {
		return c.decryptGCM(encoded)
	}
	if version, _, found := strings.Cut(ciphertext, ":"); found && isVersionTag(version) {
		return "", fmt.Errorf("unsupported ciphertext version %q", version)
	}
	return c.decryptLegacyCFB(ciphertext)
}

func (c *AESCrypto) gcm() (cipher.AEAD, error) {
	block, err := aes.NewCipher(c.key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (c *AESCrypto) decryptGCM(encoded string) (string, error) {
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", err
	}
	aead, err := c.gcm()
	if err != nil {
		return "", err
	}
	if len(data) < aead.NonceSize()+aead.Overhead() {
		return "", errors.New("ciphertext too short")
	}
	nonce, sealed := data[:aead.NonceSize()], data[aead.NonceSize():]
	plaintext, err := aead.Open(nil, nonce, sealed, nil)
	if err != nil {
		return "", fmt.Errorf("ciphertext failed authentication: %w", err)
	}
	return string(plaintext), nil
}

// decryptLegacyCFB reads credentials stored before the v2 format. CFB is
// unauthenticated and deprecated as of Go 1.24; the path stays until no
// legacy rows remain, so a rollback can still read every row written before
// the upgrade (#766).
func (c *AESCrypto) decryptLegacyCFB(ciphertext string) (string, error) {
	ciphertextBytes, err := base64.StdEncoding.DecodeString(ciphertext)
	if err != nil {
		return "", err
	}

	block, err := aes.NewCipher(c.key)
	if err != nil {
		return "", err
	}

	if len(ciphertextBytes) < aes.BlockSize {
		return "", fmt.Errorf("ciphertext too short")
	}

	iv := ciphertextBytes[:aes.BlockSize]
	ciphertextBytes = ciphertextBytes[aes.BlockSize:]

	stream := cipher.NewCFBDecrypter(block, iv) //nolint:staticcheck // SA1019: legacy read path until no CFB rows remain; see #766
	stream.XORKeyStream(ciphertextBytes, ciphertextBytes)

	return string(ciphertextBytes), nil
}

// isVersionTag reports whether s looks like a format tag such as "v3": a "v"
// followed by digits. Legacy ciphertext is plain base64 and never has a colon.
func isVersionTag(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for _, r := range s[1:] {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
