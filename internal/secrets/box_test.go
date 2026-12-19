package secrets

import (
	"bytes"
	"strings"
	"testing"
)

func TestSealOpen(t *testing.T) {
	key, err := ParseKey(strings.Repeat("ab", 32))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := New(key)
	sealed := b.Seal([]byte("token-1"), "kernel:eu-1")
	if bytes.Contains(sealed, []byte("token-1")) {
		t.Fatal("the secret is visible in the sealed value")
	}
	got, err := b.Open(sealed, "kernel:eu-1")
	if err != nil || string(got) != "token-1" {
		t.Fatalf("open = %q, %v", got, err)
	}
	if _, err := b.Open(sealed, "kernel:eu-2"); err == nil {
		t.Fatal("a value sealed for one kernel opened for another")
	}
	sealed[len(sealed)-1] ^= 1
	if _, err := b.Open(sealed, "kernel:eu-1"); err == nil {
		t.Fatal("a changed value opened")
	}
}

func TestParseKey(t *testing.T) {
	for _, bad := range []string{"", "short", strings.Repeat("zz", 32)} {
		if _, err := ParseKey(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	if _, err := ParseKey("MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY="); err != nil {
		t.Errorf("base64: %v", err)
	}
}
