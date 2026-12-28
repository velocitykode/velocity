package web

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// TestCheckOrigin checks which origins checkOrigin takes, and why it refuses the rest.
func TestCheckOrigin(t *testing.T) {
	for _, tt := range []struct {
		origin, want string
	}{
		{"https://app.example.com", ""},
		{"https://app.example.com:8443", ""},
		{"https://[::1]:3000", ""},
		{"http://127.0.0.1:8080", ""},
		{"chrome-extension://abcdef", ""},
		{"*", "scheme is required"},
		{"https://App.Example.com", "not a serialized origin; write https://app.example.com"},
		{"https://*.example.com", "a * is not a wildcard; list each origin"},
		{"http://web_app:3000", ""},
		{"http://my_app.localhost", ""},
		{"http://a~b!c$d", ""},
		{"https://b\u00fccher.example", "has a character a browser never sends"},
		{"http://a<b", "has a character a browser never sends"},
		{"http://a%25b", "has a character a browser never sends"},
		{"http://a,b", "has a character a browser never sends"},
		{"https://[fe80::1%25en0]", `host "fe80::1%en0" is not an IPv6 address`},
		{"https://a:99999999999999999999", "port 99999999999999999999 is out of range"},
		{"https://a:443", "not a serialized origin; write https://a"},
		{"http://[2001:db8::1]", ""},
		{"http://[2001:db8:0:0:1:0:0:1]", "not a serialized origin; write http://[2001:db8::1:0:0:1]"},
		{"http://[1:0:0:2:0:0:0:3]", "not a serialized origin; write http://[1:0:0:2::3]"},
		{"https://[::ffff:102:304]", `host "::ffff:102:304" is not an IPv6 address`},
	} {
		err := checkOrigin(tt.origin)
		if tt.want == "" && err != nil || tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("checkOrigin(%q) = %v, want %q", tt.origin, err, tt.want)
		}
	}
}

// TestCheckName checks which method and header names checkName takes.
func TestCheckName(t *testing.T) {
	for v, ok := range map[string]bool{"PUT": true, "patch": true, "X-Token": true, "*": false, "": false, "X Token": false, "PUT,DELETE": false} {
		if err := checkName(v); (err == nil) != ok {
			t.Errorf("checkName(%q) = %v, want ok %v", v, err, ok)
		}
	}
}

// TestCheckMaxAge checks which max ages checkMaxAge takes.
func TestCheckMaxAge(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0:                       "",
		time.Second:             "",
		2 * time.Hour:           "",
		-time.Second:            "max age -1s is below zero",
		1500 * time.Millisecond: "max age 1.5s is not whole seconds",
		time.Nanosecond:         "max age 1ns is not whole seconds",
	} {
		if err := checkMaxAge(d); fmt.Sprint(err) != want && !(want == "" && err == nil) {
			t.Errorf("checkMaxAge(%s) = %v, want %q", d, err, want)
		}
	}
}
