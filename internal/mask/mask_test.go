package mask

import (
	"strings"
	"testing"
)

// TestText checks what Text masks, and that it keeps every other text.
func TestText(t *testing.T) {
	for _, c := range []struct {
		name, text string
		n          int
		want       string
	}{
		{"plain", "line one\nline two", 100, "line one\nline two"},
		{"plain URL", "get https://h.example/a?page=2 failed", 100, "get https://h.example/a?page=2 failed"},
		{"user info", "open postgres://ada:s1@db.example/app: no", 100, "open postgres://%5Bsecret%5D@db.example/app: no"},
		{"query", "https://h.example/?token=s1", 100, "https://h.example/?token=%5Bsecret%5D"},
		{"bearer", "sent Bearer s1, refused", 100, "sent Bearer [secret], refused"},
		{"cut", "héllo", 2, "h"},
		{"cut URL", "open https://s1s1@h.example/", 16, "open https://[secret]"},
	} {
		got := Text(c.text, c.n)
		if got != c.want {
			t.Errorf("%s: Text = %q, want %q", c.name, got, c.want)
		}

		// A queue's error is masked again in the log, which changes nothing.
		if again := Text(got, 100); again != got {
			t.Errorf("%s: masked twice = %q, want %q", c.name, again, got)
		}
	}
}

// TestKey checks which keys name a secret.
func TestKey(t *testing.T) {
	for k := range strings.FieldsSeq("password clientSecret APIkey api-key refresh_token Set-Cookie") {
		if !Key(k) {
			t.Errorf("Key(%q) = false", k)
		}
	}

	for k := range strings.FieldsSeq("page tokens secretary id") {
		if Key(k) {
			t.Errorf("Key(%q) = true", k)
		}
	}
}
