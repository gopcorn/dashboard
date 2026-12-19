// Package auth holds the password rules, the hashing and the sign-in limits.
package auth

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/argon2"
)

// argon2id settings (OWASP: 19 MiB, 2 passes, 1 lane is the floor; these are above it).
const (
	argonMemory  = 64 * 1024
	argonTime    = 3
	argonThreads = 2
	argonKeyLen  = 32
	saltLen      = 16
	// MinLength is the shortest password. Length is the rule that matters; there is no forced rotation.
	MinLength = 12
	maxLength = 256
)

// HashPassword returns an encoded argon2id hash.
func HashPassword(pw string) (string, error) {
	salt := make([]byte, saltLen)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	key := argon2.IDKey([]byte(pw), salt, argonTime, argonMemory, argonThreads, argonKeyLen)
	return fmt.Sprintf("$argon2id$v=%d$m=%d,t=%d,p=%d$%s$%s", argon2.Version, argonMemory, argonTime, argonThreads,
		base64.RawStdEncoding.EncodeToString(salt), base64.RawStdEncoding.EncodeToString(key)), nil
}

// VerifyPassword compares in constant time. A malformed hash never matches.
func VerifyPassword(encoded, pw string) bool {
	parts := strings.Split(encoded, "$")
	if len(parts) != 6 || parts[1] != "argon2id" {
		return false
	}
	var v, m, t, p int
	if _, err := fmt.Sscanf(parts[2], "v=%d", &v); err != nil || v != argon2.Version {
		return false
	}
	if _, err := fmt.Sscanf(parts[3], "m=%d,t=%d,p=%d", &m, &t, &p); err != nil || m <= 0 || m > 1<<20 || t <= 0 || t > 20 || p <= 0 || p > 16 {
		return false
	}
	salt, err1 := base64.RawStdEncoding.DecodeString(parts[4])
	want, err2 := base64.RawStdEncoding.DecodeString(parts[5])
	if err1 != nil || err2 != nil || len(want) == 0 {
		return false
	}
	got := argon2.IDKey([]byte(pw), salt, uint32(t), uint32(m), uint8(p), uint32(len(want)))
	return subtle.ConstantTimeCompare(got, want) == 1
}

// DummyVerify spends the time of a real check, so that an unknown user name takes as long as a known one.
func DummyVerify(pw string) {
	_ = argon2.IDKey([]byte(pw), make([]byte, saltLen), argonTime, argonMemory, argonThreads, argonKeyLen)
}

// Policy checks new passwords: at least 12 characters, not a common or leaked
// password, not the user name. It forces no rotation and no character classes.
type Policy struct{ blocked map[string]struct{} }

// NewPolicy returns a policy. file, if set, is a list of extra passwords to refuse, one a line
// (for example a leaked-password list that you downloaded).
func NewPolicy(file string) (*Policy, error) {
	p := &Policy{blocked: map[string]struct{}{}}
	for _, w := range strings.Fields(commonPasswords) {
		p.blocked[w] = struct{}{}
	}
	if file != "" {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("password blocklist: %w", err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if w := strings.ToLower(strings.TrimSpace(line)); w != "" {
				p.blocked[w] = struct{}{}
			}
		}
	}
	return p, nil
}

// Check returns nil when the password is allowed.
func (p *Policy) Check(username, pw string) error {
	n := utf8.RuneCountInString(pw)
	switch {
	case n < MinLength:
		return fmt.Errorf("the password needs at least %d characters", MinLength)
	case len(pw) > maxLength:
		return errors.New("the password is too long")
	}
	low := strings.ToLower(pw)
	if _, bad := p.blocked[low]; bad {
		return errors.New("this password is too common or has leaked; choose another")
	}
	if u := strings.ToLower(username); u != "" && (low == u || strings.Contains(low, u) && n < MinLength+len(u)) {
		return errors.New("the password must not be, or be built on, the user name")
	}
	if strings.Count(low, string([]rune(low)[0])) == n {
		return errors.New("the password is one character repeated")
	}
	for _, seq := range []string{"0123456789012", "abcdefghijklmnopqrstuvwxyz", "qwertyuiopasdfghjkl", "1234567890"} {
		if strings.Contains(seq, low) {
			return errors.New("the password is a keyboard or number sequence")
		}
	}
	return nil
}

// GeneratePassword makes a random one-time password for a new user or a reset.
func GeneratePassword() string {
	const alphabet = "abcdefghijkmnpqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789"
	b := make([]byte, 20)
	_, _ = rand.Read(b)
	out := make([]byte, len(b))
	for i, v := range b {
		out[i] = alphabet[int(v)%len(alphabet)]
	}
	return string(out)
}

// commonPasswords is a short list of the passwords that guessers try first,
// at the length this policy allows. Add a larger list with DASHBOARD_PASSWORD_BLOCKLIST.
const commonPasswords = `
password1234 password12345 password123456 passwordpassword changemechangeme change-me-please
123456789012 1234567890123 12345678901234 123456789abc 1q2w3e4r5t6y qwertyuiop12 qwertyuiopas
qwerty123456 qwertyqwerty asdfghjkl123 asdfasdfasdf zxcvbnm12345 letmeinletmein welcome12345
welcome123456 administrator admin1234567 admin12345678 administrator1 iloveyou1234 iloveyou12345
monkey123456 dragon123456 football1234 baseball1234 superman1234 trustno1trustno1 sunshine1234
princess1234 master123456 shadow123456 abc123abc123 abcdefg12345 111111111111 000000000000
aaaaaaaaaaaa passw0rd1234 p@ssw0rd1234 p@ssword1234 pass1234word secret123456 secretsecret
gopcorn12345 dashboard123 dashboard1234 kernel123456 kernelkernel changeme1234 changeme12345
letmein12345 login1234567 hello1234567 test12345678 testtesttest default12345 qazwsxedcrfv
1qaz2wsx3edc zaq12wsxcde3 q1w2e3r4t5y6 password!234 password@123 password#123 summer123456
winter123456 spring123456 autumn123456 football12345 liverpool123 manchester123 arsenal12345
`
