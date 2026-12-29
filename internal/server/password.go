package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

// OWASP's recommended minimum for Argon2id: 19 MiB, 2 passes, 1 thread.
const (
	argonMemory = 19 * 1024
	argonTime   = 2
	argonKeyLen = 32
)

// argonSlots limits how many requests hash at once. That bounds the memory hashing uses. The memory
// of waiting requests is bounded by argonWait and the small body of a sign-in.
var argonSlots = make(chan struct{}, 4)

const argonWait = 2 * time.Second

// takeArgonSlot must succeed before a request hashes anything. Call release after the last hash.
func takeArgonSlot(ctx context.Context) (release func(), err error) {
	ctx, cancel := context.WithTimeout(ctx, argonWait)
	defer cancel()
	select {
	case argonSlots <- struct{}{}:
		return func() { <-argonSlots }, nil
	case <-ctx.Done():
		return nil, problemError{Status: http.StatusServiceUnavailable, Code: "server_busy"}
	}
}

func argon(secret, salt []byte, passes, memory uint32) []byte {
	return argon2.IDKey(secret, salt, passes, memory, 1, argonKeyLen)
}

// hashPassword returns the hash with its parameters, in the usual PHC format.
func hashPassword(password string) string {
	salt := make([]byte, 16)
	rand.Read(salt)
	key := argon([]byte(password), salt, argonTime, argonMemory)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=1$%s$%s", argon2.Version, argonMemory, argonTime,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key))
}

func verifyPassword(hash, password string) (bool, error) {
	parts := strings.Split(hash, "$")
	if len(parts) != 6 {
		return false, fmt.Errorf("stored password hash has %d parts", len(parts))
	}
	var memory, passes uint32
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=1", &memory, &passes); err != nil {
		return false, fmt.Errorf("stored password hash: %w", err)
	}
	salt, err := base64.RawStdEncoding.DecodeString(parts[4])
	if err != nil {
		return false, fmt.Errorf("stored password hash: %w", err)
	}
	want, err := base64.RawStdEncoding.DecodeString(parts[5])
	if err != nil {
		return false, fmt.Errorf("stored password hash: %w", err)
	}
	return subtle.ConstantTimeCompare(argon([]byte(password), salt, passes, memory), want) == 1, nil
}
