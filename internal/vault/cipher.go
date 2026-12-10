// Package vault implements Ansible Vault 1.1/1.2 (AES256) encryption,
// decryption, credential ledger resolution, preflight validation, and masking.
package vault

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/pbkdf2"
)

const (
	vaultPrefix     = "$ANSIBLE_VAULT;"
	vaultHeader11   = "$ANSIBLE_VAULT;1.1;AES256"
	pbkdf2Iter      = 10000
	pbkdf2KeyLen    = 80 // 32 cipherKey + 32 hmacKey + 16 IV
	saltLen         = 32
	aesBlockSize    = 16
	wrapLineWidth   = 80
)

var (
	// ErrInvalidFormat indicates malformed Ansible Vault ciphertext.
	ErrInvalidFormat = errors.New("invalid ansible-vault format")
	// ErrInvalidPassword indicates HMAC mismatch or invalid PKCS#7 padding.
	ErrInvalidPassword = errors.New("decryption failed (wrong password or corrupted vault data)")
)

// IsEncrypted reports whether data begins with an Ansible Vault header.
func IsEncrypted(data []byte) bool {
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	return bytes.HasPrefix(trimmed, []byte(vaultPrefix))
}

// Encrypt encrypts plaintext into Ansible Vault 1.1 AES256 format.
func Encrypt(plaintext []byte, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("vault password cannot be empty")
	}

	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return nil, fmt.Errorf("generate salt: %w", err)
	}

	cipherKey, hmacKey, iv := deriveKeys(password, salt)

	padded := pkcs7Pad(plaintext, aesBlockSize)
	block, err := aes.NewCipher(cipherKey)
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	ciphertext := make([]byte, len(padded))
	cipher.NewCTR(block, iv).XORKeyStream(ciphertext, padded)

	mac := hmac.New(sha256.New, hmacKey)
	mac.Write(ciphertext)
	sum := mac.Sum(nil)

	inner := fmt.Sprintf("%x\n%x\n%x", salt, sum, ciphertext)
	outerHex := hex.EncodeToString([]byte(inner))

	var out strings.Builder
	out.Grow(len(vaultHeader11) + 1 + len(outerHex) + len(outerHex)/wrapLineWidth + 2)
	out.WriteString(vaultHeader11)
	out.WriteByte('\n')
	for i := 0; i < len(outerHex); i += wrapLineWidth {
		end := i + wrapLineWidth
		if end > len(outerHex) {
			end = len(outerHex)
		}
		out.WriteString(outerHex[i:end])
		out.WriteByte('\n')
	}
	return []byte(out.String()), nil
}

// Decrypt decrypts Ansible Vault 1.1/1.2 AES256 ciphertext using password.
func Decrypt(data []byte, password string) ([]byte, error) {
	if password == "" {
		return nil, errors.New("vault password cannot be empty")
	}

	norm := strings.ReplaceAll(string(data), "\r\n", "\n")
	norm = strings.TrimSpace(norm)
	lines := strings.Split(norm, "\n")
	if len(lines) < 2 {
		return nil, ErrInvalidFormat
	}

	if err := validateHeader(lines[0]); err != nil {
		return nil, err
	}

	var body strings.Builder
	for _, l := range lines[1:] {
		body.WriteString(strings.TrimSpace(l))
	}
	innerBytes, err := hex.DecodeString(body.String())
	if err != nil {
		return nil, fmt.Errorf("%w: outer hex decode: %v", ErrInvalidFormat, err)
	}

	parts := strings.Split(strings.TrimSpace(string(innerBytes)), "\n")
	if len(parts) != 3 {
		return nil, fmt.Errorf("%w: expected 3 inner sections, got %d", ErrInvalidFormat, len(parts))
	}

	salt, err := hex.DecodeString(strings.TrimSpace(parts[0]))
	if err != nil || len(salt) == 0 {
		return nil, fmt.Errorf("%w: invalid salt", ErrInvalidFormat)
	}
	wantHMAC, err := hex.DecodeString(strings.TrimSpace(parts[1]))
	if err != nil || len(wantHMAC) != sha256.Size {
		return nil, fmt.Errorf("%w: invalid hmac", ErrInvalidFormat)
	}
	ciphertext, err := hex.DecodeString(strings.TrimSpace(parts[2]))
	if err != nil {
		return nil, fmt.Errorf("%w: invalid ciphertext", ErrInvalidFormat)
	}

	cipherKey, hmacKey, iv := deriveKeys(password, salt)

	mac := hmac.New(sha256.New, hmacKey)
	mac.Write(ciphertext)
	gotHMAC := mac.Sum(nil)
	if !hmac.Equal(gotHMAC, wantHMAC) {
		return nil, ErrInvalidPassword
	}

	block, err := aes.NewCipher(cipherKey)
	if err != nil {
		return nil, fmt.Errorf("aes cipher: %w", err)
	}
	padded := make([]byte, len(ciphertext))
	cipher.NewCTR(block, iv).XORKeyStream(padded, ciphertext)

	plaintext, err := pkcs7Unpad(padded, aesBlockSize)
	if err != nil {
		return nil, ErrInvalidPassword
	}
	return plaintext, nil
}

func validateHeader(header string) error {
	fields := strings.Split(strings.TrimSpace(header), ";")
	if len(fields) < 3 || fields[0] != "$ANSIBLE_VAULT" {
		return ErrInvalidFormat
	}
	if fields[1] != "1.1" && fields[1] != "1.2" {
		return fmt.Errorf("%w: unsupported version %q", ErrInvalidFormat, fields[1])
	}
	if fields[2] != "AES256" {
		return fmt.Errorf("%w: unsupported cipher %q", ErrInvalidFormat, fields[2])
	}
	return nil
}

func deriveKeys(password string, salt []byte) (cipherKey, hmacKey, iv []byte) {
	dk := pbkdf2.Key([]byte(password), salt, pbkdf2Iter, pbkdf2KeyLen, sha256.New)
	return dk[0:32], dk[32:64], dk[64:80]
}

func pkcs7Pad(data []byte, blockSize int) []byte {
	padLen := blockSize - (len(data) % blockSize)
	pad := bytes.Repeat([]byte{byte(padLen)}, padLen)
	out := make([]byte, len(data)+padLen)
	copy(out, data)
	copy(out[len(data):], pad)
	return out
}

func pkcs7Unpad(data []byte, blockSize int) ([]byte, error) {
	if len(data) == 0 || len(data)%blockSize != 0 {
		return nil, errors.New("invalid padded length")
	}
	padLen := int(data[len(data)-1])
	if padLen == 0 || padLen > blockSize || padLen > len(data) {
		return nil, errors.New("invalid padding byte")
	}
	for i := len(data) - padLen; i < len(data); i++ {
		if data[i] != byte(padLen) {
			return nil, errors.New("padding mismatch")
		}
	}
	return data[:len(data)-padLen], nil
}
