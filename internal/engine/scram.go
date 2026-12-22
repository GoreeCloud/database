package engine

import (
	"crypto/hmac"
	"crypto/pbkdf2"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
)

const (
	scramIterations = 4096
	scramSaltBytes  = 16
	passwordBytes   = 32
)

// NewPassword returns a random 256-bit password in URL-safe ASCII, which needs
// no SASLprep normalization.
func NewPassword() string {
	raw := make([]byte, passwordBytes)
	rand.Read(raw) // Never returns an error; the runtime aborts if entropy fails.
	return base64.RawURLEncoding.EncodeToString(raw)
}

// Verifier derives the PostgreSQL SCRAM-SHA-256 verifier (RFC 5802, RFC 7677)
// here, so the engine and its logs never receive the plaintext password.
func Verifier(password string) (string, error) {
	salt := make([]byte, scramSaltBytes)
	rand.Read(salt)
	stored, server, err := scramKeys(password, salt, scramIterations)
	if err != nil {
		return "", err
	}
	enc := base64.StdEncoding.EncodeToString
	return fmt.Sprintf("SCRAM-SHA-256$%d:%s$%s:%s", scramIterations, enc(salt), enc(stored), enc(server)), nil
}

func scramKeys(password string, salt []byte, iterations int) (stored, server []byte, err error) {
	if password == "" {
		return nil, nil, errors.New("password is empty")
	}
	for _, r := range password {
		if r < 0x21 || r > 0x7e {
			return nil, nil, errors.New("password must be printable ASCII without spaces")
		}
	}
	salted, err := pbkdf2.Key(sha256.New, password, salt, iterations, sha256.Size)
	if err != nil {
		return nil, nil, errors.New("cannot derive password verifier")
	}
	sum := sha256.Sum256(mac(salted, "Client Key"))
	return sum[:], mac(salted, "Server Key"), nil
}

func mac(key []byte, message string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(message))
	return h.Sum(nil)
}
