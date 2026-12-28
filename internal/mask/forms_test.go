package mask

import (
	"encoding/json"
	"net/url"
	"strings"
	"testing"
	"time"
)

// parseText returns the error of url.Parse for raw, or fails t.
func parseText(t *testing.T, raw string) string {
	t.Helper()
	_, err := url.Parse(raw)
	if err == nil {
		t.Fatalf("url.Parse(%q) = no error", raw)
	}

	return err.Error()
}

// secretTexts are texts that hold HUSH as a password or a token, in the
// forms of a URL that Text knows.
func secretTexts(t *testing.T) []string {
	t.Helper()
	b, err := json.Marshal(map[string]string{"u": "https://h.example/?a=1&token=HUSH&b=2"})
	if err != nil {
		t.Fatal(err)
	}

	return []string{
		// A password that starts with a delimiter, or digits before one.
		"connect postgres://app:/HUSH@db.example/shop: timeout",
		"postgres://u:#HUSH@h/db",
		"postgres://u:?HUSH@h/db",
		"postgres://u:12/HUSH@h/db",
		"postgres://u:12?HUSH@h/db",
		"postgres://u:12#HUSH@h/db",
		"postgres://u:1234567/HUSH@h/db",
		"redis://:/HUSH@h:6379/0",
		"https://u:/HUSH@h.example/a",
		"https://ada.l:/HUSH@h.example/a",
		"redis://u:12/HUSH@h.example/a",
		"https://u:12#HUSH@h.example/a",
		// A user info on the web, and a secret beside a host with a port.
		"get http://ada:HUSH@users:8080/users/1 failed",
		"get http://ada:HUSH@users:8080/users/ada@example.com failed",
		"get http://users:8080/users/ada@example.com?token=HUSH",
		"get http://users:8080/?mail=ada@example.com&token=HUSH",
		"postgres://u:x/HUSH@h/db",
		// A password that holds a space, a quote or an angle bracket.
		`dial postgres://u:x"HUSH@h/db: no`,
		"dial postgres://u:x'HUSH@h/db: no",
		"dial postgres://u:x<HUSH@h/db: no",
		"dial postgres://u:x>HUSH@h/db: no",
		"dial postgres://u:x HUSH@h/db: no",
		"dial postgres://u:x y HUSH@h/db: no",
		"dial postgres://u: HUSH@h/db: no",
		`dial postgres://u:"HUSH@h/db: no`,
		"dial postgres://u:12 HUSH@h/db: no",
		"dial postgres://u:/x HUSH@h/db: no",
		// The errors of url.Parse, which quote the URL and pieces of it.
		parseText(t, "postgres://u:x HUSH@h/db"),
		parseText(t, `postgres://u:x"HUSH@h/db`),
		parseText(t, "postgres://u:12 HUSH@h/db"),
		parseText(t, "postgres://u: a HUSH@h/db"),
		parseText(t, "postgres://u:HUSH/x@h/db"),
		parseText(t, "postgres://u:%HUSH@h/db"),
		// The same words around a URL in another text.
		`cannot parse "postgres://u:/HUSH@h/db"`,
		`cannot parse "postgres://u:/HUSH@h/db", giving up`,
		`(parse "postgres://u:x HUSH@h/db")`,
		`parse "postgres://u:12/HUSH@h/db" failed`,
		// A secret value with an @ in it, beside a host with a port.
		"postgres://db.example:5432/app?user=u&password=ab@HUSH",
		"postgres://db.example:5432/app?mail=a@b.example&password=ab@HUSH",
		"postgres://db.example:/app?password=ab@HUSH",
		"postgres://db.example:x/app?password=ab@HUSH",
		"dial postgres://u:x y@db.example/app?password=ab@HUSH",
		"redis://cache:6379/0?password=ab@HUSH",
		"http://web:8080/#token=ab@HUSH",
		`{"u":"redis://cache:6379/0?a=1\u0026password=ab@HUSH"}`,
		parseText(t, "postgres://db.example:x/app?password=ab@HUSH"),
		// A bearer token after a secret key.
		"GET /ws?authorization=Bearer HUSH",
		"GET /ws?a=1&token=Bearer HUSH",
		"a=1;token=Bearer HUSH",
		"/ws#token=bearer HUSH",
		"/ws?token=a,Bearer HUSH",
		"Bearer Bearer HUSH",
		"/ws?token=Bearer bearer HUSH",
		// The same in a URL, which ends at the space.
		"https://h/ws?authorization=Bearer HUSH",
		"wss://h/ws?a=1&token=Bearer HUSH",
		"https://h/?token=Bearer HUSH",
		"https://h/?token=Bearer Bearer HUSH",
		"https://h/?token=a,Bearer HUSH",
		"get https://h/ failed: Bearer Bearer HUSH",
		"https://h/#next=https://i/?token=Bearer HUSH",
		"https://h/?next=/cb?token=Bearer HUSH",
		"https://h/?next=%2Fcb%3Ftoken%3DBearer HUSH",
		"https://h/#https://i/?authorization=Bearer HUSH",
		`{"u":"https://h/#/r?a=1\u0026token=Bearer HUSH"}`,
		"Bearer https://u:HUSH@h",
		"https://h/?token=Bearer HUSHhttps://i/",
		// JSON writes & as \u0026.
		string(b),
		`{"u":"https://h.example/?token=HUSH\u0026b=2"}`,
		// A token in a fragment or in a path without a scheme.
		"https://h/#/route?token=HUSH",
		"https://h/#/route?a=1&token=HUSH",
		"GET /reset?token=HUSH",
		"GET /reset?a=1&token=HUSH: 404",
		`GET "/reset?a=1\u0026token=HUSH"`,
		// URLs inside those.
		"https://h/#next=https://i/?token=HUSH",
		"https://h/#https://u:HUSH@i",
		"https://h/#https://u:HUSH@i?a=1",
		"https://h/#https://u:/HUSH@i",
		"https://h/?next=/cb?token=HUSH",
		"https://h/?next=%2Fcb%3Ftoken%3DHUSH",
		"https://h/?next=https://u:/HUSH@i/",
		"https://h/?next=" + url.QueryEscape("postgres://u:/HUSH@i/"),
		"https://h/?https://u:HUSH@i/",
		"https://a.example/https://u:/HUSH@h/",
	}
}

// TestSecretForms checks that no form shows its secret, with text around it
// and at each place the text can be cut, and that masking twice is safe.
func TestSecretForms(t *testing.T) {
	for _, s := range secretTexts(t) {
		got := Text(s, 1000)
		if strings.Contains(got, "HUSH") || !strings.Contains(got, "secret") {
			t.Errorf("Text(%q) = %q", s, got)
		}

		if again := Text(got, 1000); strings.Contains(again, "HUSH") {
			t.Errorf("twice: Text(%q) = %q", got, again)
		}

		if got := Text("panic: job 7: "+s+" next try at 12:30", 1000); strings.Contains(got, "HUSH") || !strings.HasPrefix(got, "panic: job 7: ") || !strings.HasSuffix(got, " next try at 12:30") {
			t.Errorf("Text(%q) with text around it = %q", s, got)
		}

		for n := range len(s) {
			if got := Text(s, n); strings.Contains(got, "HU") {
				t.Errorf("Text(%q, %d) = %q", s, n, got)
			}
		}
	}
}

// TestPlainStays checks that a text without a secret stays as it is.
func TestPlainStays(t *testing.T) {
	for _, s := range []string{
		"the job failed: no such user, try again at 12:30:45",
		"mail to ada@example.com refused: 550 5.1.1",
		"2026-12-28T18:24:07+05:00 took 1m2.5s",
		"cannot use map[string]any as *url.URL in go.vel.build/velocity/db.Config{Port:5432}",
		"dial tcp 127.0.0.1:5432: connect: connection refused",
		"dial tcp [::1]:5432: connect: connection refused",
		"get http://localhost:4000: refused for ada@example.com",
		"get http://localhost:4000/users/ada@example.com: 404",
		"get http://localhost:4000/@vite/client: 404",
		"get http://web:8080/@vite/client: 404",
		"get http://web:8080/?email=ada@example.com: 404",
		"get http://web:8080?a@b: 404",
		`Get "http://users:8080/users/ada@example.com": dial tcp: lookup users: no such host`,
		`Get "http://registry:5000/v2/app@sha256:abcd/manifests": EOF`,
		`Get "https://npm:4873/pkg/@scope/x@1.2.3": EOF`,
		"get http://127.0.0.1:4000/?email=ada@example.com failed",
		"get http://[::1]:4000/?email=ada@example.com failed",
		"get https://h.example:8443/users/ada@example.com failed",
		"get https://h.example/@ada/post?page=2#top failed for ada@example.com",
		"get https://h.example: ada@example.com is unknown",
		"dial postgres://db:5432 ada@example.com",
		"dial postgres://db.example:5432/shop: refused, mail ada@example.com",
		"dial postgres://a:5432,b:5432/shop: refused, mail ada@example.com",
		"open http://localhost:4000, then mail ada@example.com",
		"open (https://h.example:8443), then http://web:8080.",
		`{"u":"redis://cache:6379","mail":"ada@example.com"}`,
		`{"u":"https://h.example/?a=1\u0026b=2","mail":"ada@example.com"}`,
		"GET /reset?page=2&sort=name: 404",
		"what is a=b? c=d&e=f, x == y",
		`parse "http://a b.example/": invalid character " " in host name`,
		`parse "/a%zz": invalid URL escape "%zz"`,
		"https://h.example/#/route?page=2",
		"file:///var/log/app.log: no space left",
		"SELECT * FROM users WHERE token = $1",
	} {
		if got := Text(s, 1000); got != s {
			t.Errorf("Text(%q) = %q", s, got)
		}
	}
}

// TestHideRest checks that what follows a hidden password stays.
func TestHideRest(t *testing.T) {
	for s, want := range map[string]string{
		"connect postgres://app:/x@db.example/shop: timeout": "connect postgres://%5Bsecret%5D@db.example/shop: timeout",
		`dial postgres://u:x"y@h/db: no`:                     "dial postgres://%5Bsecret%5D@h/db: no",
		`parse "postgres://u:x y@h/db": net/url: bad`:        `parse "postgres://%5Bsecret%5D@h/db": net/url: bad`,
		"http://users:8080/ada@x.example?token=x":            "http://users:8080/ada@x.example?token=%5Bsecret%5D",
		"http://ada:x@users:8080/ada@x.example":              "http://%5Bsecret%5D@users:8080/ada@x.example",
		"postgres://db.example:5432/app?password=a@b&user=u": "postgres://db.example:5432/app?password=%5Bsecret%5D&user=u",
		"GET /ws?authorization=Bearer x":                     "GET /ws?authorization=Bearer [secret]",
		"https://h/ws?authorization=Bearer x failed":         "https://h/ws?authorization=%5Bsecret%5D [secret] failed",
		"Bearer https://u:x@h/a failed":                      "Bearer [secret]url://%5Bsecret%5D@h/a failed",
		"GET /reset?a=1&token=x: 404":                        "GET /reset?a=1&token=%5Bsecret%5D 404",
		`"https://h/?token=x\u0026b=2"`:                      `"https://h/?b=2\u0026token=%5Bsecret%5D"`,
	} {
		if got := Text(s, 1000); got != want {
			t.Errorf("Text(%q) = %q, want %q", s, got, want)
		}
	}
}

// TestLongText checks that no text of the log's 8 KiB takes long to mask.
func TestLongText(t *testing.T) {
	for _, piece := range []string{"w", "a=b&", "?token=x", "x://", "a://b:/", "a://b:c ", "a://b: @", `parse "a://b:c`, "://", "@", "a://b:1/?n=", `\u0026`, "https://u:p@h/?a=b ", "https://h/?n=https://", "Bearer ", "?token=Bearer ", "https://h/?token=Bearer x ", "Bearer x://", "x=bearer "} {
		s := strings.Repeat(piece, 8<<10/len(piece))
		start := time.Now()
		Text(s, 8<<10)
		if took := time.Since(start); took > 250*time.Millisecond {
			t.Errorf("%q repeated took %v", piece, took)
		}
	}
}
