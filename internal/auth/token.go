package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"strings"
)

// NewToken returns a random URL-safe token (256 bits) and the hash to store.
// Only the hash goes in the database; the token goes in the email link.
func NewToken() (token string, hash []byte) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err) // crypto/rand never fails on supported platforms
	}
	token = base64.RawURLEncoding.EncodeToString(b)
	return token, HashToken(token)
}

// HashToken hashes a token for lookup. SHA-256 is enough here because the
// tokens are long and random, unlike passwords.
func HashToken(token string) []byte {
	sum := sha256.Sum256([]byte(token))
	return sum[:]
}

// RecoveryCodeCount is how many recovery codes a user gets.
const RecoveryCodeCount = 10

// 32 characters without look-alikes (no i, l, o, 1).
var recoveryEncoding = base32.NewEncoding("abcdefghjkmnpqrstuvwxyz023456789").WithPadding(base32.NoPadding)

// NewRecoveryCode returns a code like "k7m2q-p9xw4" (50 bits of randomness).
func NewRecoveryCode() string {
	b := make([]byte, 7)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	s := recoveryEncoding.EncodeToString(b)[:10]
	return s[:5] + "-" + s[5:]
}

// NormalizeRecoveryCode lower-cases a code and removes spaces and dashes,
// so "K7M2Q P9XW4" and "k7m2q-p9xw4" match.
func NormalizeRecoveryCode(code string) string {
	code = strings.ToLower(code)
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, code)
}

// HashRecoveryCode hashes a code for storage.
func HashRecoveryCode(code string) []byte {
	return HashToken("recovery:" + NormalizeRecoveryCode(code))
}
