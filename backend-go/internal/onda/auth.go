package onda

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	"golang.org/x/crypto/argon2"
)

// Argon2id PHC hashing/verification compatible with the npm `argon2` package,
// which hashes with argon2id, m=65536 KiB, t=3, p=4, 16-byte salt, 32-byte
// output (the PHC string records the parameters; verify reads them back).

func randomBytes(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

func HashPassword(password string) (string, error) {
	salt := randomBytes(16)
	out := argon2.IDKey([]byte(password), salt, 3, 65536, 4, 32)
	return fmt.Sprintf("$argon2id$v=19$m=65536,t=3,p=4$%s$%s",
		base64.RawStdEncoding.EncodeToString(salt),
		base64.RawStdEncoding.EncodeToString(out)), nil
}

func VerifyPassword(encoded, password string) bool {
	parts := strings.Split(encoded, "$")
	// ["", "argon2id", "v=19", "m=...,t=...,p=...", salt, hash]
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var mem, time uint32
	var par uint8
	for _, kv := range strings.Split(parts[3], ",") {
		kv = strings.TrimSpace(kv)
		switch {
		case strings.HasPrefix(kv, "m="):
			n, _ := strconv.ParseUint(kv[2:], 10, 32)
			mem = uint32(n)
		case strings.HasPrefix(kv, "t="):
			n, _ := strconv.ParseUint(kv[2:], 10, 32)
			time = uint32(n)
		case strings.HasPrefix(kv, "p="):
			n, _ := strconv.ParseUint(kv[2:], 10, 8)
			par = uint8(n)
		}
	}
	salt, err := decodePHC(parts[4])
	if err != nil {
		return false
	}
	want, err := decodePHC(parts[5])
	if err != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(password), salt, time, mem, par, uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

func decodePHC(s string) ([]byte, error) {
	if b, err := base64.RawStdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.StdEncoding.DecodeString(s)
}

func hexSecret(byteLen int) string { return hex.EncodeToString(randomBytes(byteLen)) }

func b64urlSecret(byteLen int) string {
	return base64.RawURLEncoding.EncodeToString(randomBytes(byteLen))
}

func sha256Hex(s string) string {
	h := sha256Of(s)
	return hex.EncodeToString(h[:])
}
