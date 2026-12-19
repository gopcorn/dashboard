package auth

import (
	"strings"
	"testing"
	"time"
)

func TestHashAndVerify(t *testing.T) {
	h, err := HashPassword("correct horse battery")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(h, "$argon2id$") || strings.Contains(h, "correct") {
		t.Fatalf("hash = %s", h)
	}
	if !VerifyPassword(h, "correct horse battery") || VerifyPassword(h, "correct horse batter") {
		t.Error("verify wrong")
	}
	for _, bad := range []string{"", "plain", "$argon2id$v=19$m=1,t=1,p=1$x$y", "$argon2id$v=19$m=99999999,t=1,p=1$AAAA$AAAA"} {
		if VerifyPassword(bad, "x") {
			t.Errorf("%q verified", bad)
		}
	}
}

func TestPolicy(t *testing.T) {
	p, err := NewPolicy("")
	if err != nil {
		t.Fatal(err)
	}
	for pw, want := range map[string]bool{
		"short":                       false,
		"password12345":               false,
		"aaaaaaaaaaaaaaaa":            false,
		"admin":                       false,
		"alice-the-user":              false, // built on the user name
		"1234567890":                  false,
		"purple-tractor-lamp-ninety":  true,
		"Tr0ub4dor&3-and-a-long-tail": true,
	} {
		err := p.Check("alice", pw)
		if (err == nil) != want {
			t.Errorf("%q: err = %v, want ok = %v", pw, err, want)
		}
	}
}

func TestLockout(t *testing.T) {
	if LockFor(4) != 0 || LockFor(5) != 30*time.Second || LockFor(6) != time.Minute || LockFor(100) != time.Hour {
		t.Errorf("lock: %v %v %v %v", LockFor(4), LockFor(5), LockFor(6), LockFor(100))
	}
	if DelayFor(0) != 0 || DelayFor(2) != 600*time.Millisecond || DelayFor(50) != 1200*time.Millisecond {
		t.Error("delay")
	}
}
