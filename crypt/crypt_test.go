package crypt_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"unicode"
	"unicode/utf8"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
)

// maxPlain is the longest plain Encrypt takes: its text is MaxText long.
const maxPlain = crypt.MaxText/4*3 - (1 + 4 + 12 + 16)

// raw returns 32 key bytes, each set to n.
func raw(n byte) []byte { return bytes.Repeat([]byte{n}, 32) }

// key returns the APP_KEY form of 32 bytes, each set to n.
func key(n byte) config.Secret { return config.NewSecret(base64.StdEncoding.EncodeToString(raw(n))) }

// keyring returns a Keyring for cfg and fails the test if New refuses it.
func keyring(t testing.TB, cfg crypt.Config) *crypt.Keyring {
	t.Helper()
	k, err := crypt.New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	return k
}

// encrypt encrypts plain for purpose and fails the test on an error.
func encrypt(t testing.TB, k *crypt.Keyring, purpose string, plain []byte) string {
	t.Helper()
	s, err := k.Encrypt(purpose, plain)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}

	return s
}

// decode returns the bytes of a message.
func decode(t testing.TB, s string) []byte {
	t.Helper()
	b, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decode %q: %v", s, err)
	}

	return b
}

// isErrDecrypt reports whether err is ErrDecrypt with no other detail.
func isErrDecrypt(err error) bool {
	return errors.Is(err, crypt.ErrDecrypt) && err.Error() == crypt.ErrDecrypt.Error()
}

// TestKnownAnswer checks Decrypt against a message built from the format
// with the standard library alone: HKDF-SHA256 of the key bytes, AES-256-GCM,
// nonce a0..ab, the head as additional data.
func TestKnownAnswer(t *testing.T) {
	k := keyring(t, crypt.Config{Key: config.NewSecret("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")})
	got, err := k.Decrypt("cookie:session", "AWMNzSmgoaKjpKWmp6ipqquX9OqTnVmx39KbVXoX2Uim2g_cOWS2")
	if err != nil || string(got) != "user=7" {
		t.Errorf("Decrypt = %q, %v, want user=7", got, err)
	}
}

// TestRoundTrip checks that Decrypt returns what Encrypt was given. The
// longest plain is in TestMaxText.
func TestRoundTrip(t *testing.T) {
	tests := []struct {
		name  string
		plain []byte
	}{
		{"empty", nil},
		{"empty slice", []byte{}},
		{"short", []byte("user=7")},
		{"binary", []byte{0, 0xff, '\n', 0x80}},
	}

	k := keyring(t, crypt.Config{Key: key(1)})
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := k.Decrypt("cookie:session", encrypt(t, k, "cookie:session", tt.plain))
			if err != nil {
				t.Fatalf("Decrypt: %v", err)
			}

			if !bytes.Equal(got, tt.plain) {
				t.Errorf("Decrypt = %d bytes, want %d", len(got), len(tt.plain))
			}
		})
	}
}

// TestEncryptDiffers checks that the same plain gives new text each time.
func TestEncryptDiffers(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})
	seen := map[string]bool{}
	for range 100 {
		s := encrypt(t, k, "cookie:session", []byte("user=7"))
		if seen[s] {
			t.Fatalf("Encrypt gave %q twice", s)
		}

		seen[s] = true
	}
}

// TestPurposeSeparate checks that text for one purpose fails under another.
func TestPurposeSeparate(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})
	purposes := []string{"cookie:session", "link:reset", "link:reset ", "link:rese", "link:reset\x00", "db:users.email", "caf\u00e9", "cafe\u0301"}
	for _, enc := range purposes {
		s := encrypt(t, k, enc, []byte("user=7"))
		for _, dec := range purposes {
			_, err := k.Decrypt(dec, s)
			switch {
			case enc == dec && err != nil:
				t.Errorf("Decrypt(%q) of text for %q: %v", dec, enc, err)
			case enc != dec && !isErrDecrypt(err):
				t.Errorf("Decrypt(%q) of text for %q = %v, want ErrDecrypt", dec, enc, err)
			}
		}
	}
}

// TestNewKeyReplaces checks that after the key is replaced, new text carries
// the new key's id and text made with the replaced key no longer decrypts.
func TestNewKeyReplaces(t *testing.T) {
	// Encrypt with the first key.
	before := keyring(t, crypt.Config{Key: key(1)})
	s := encrypt(t, before, "link:reset", []byte("user=7"))

	// New text uses the new key.
	after := keyring(t, crypt.Config{Key: key(2)})
	sum := sha256.Sum256(raw(2))
	if id := decode(t, encrypt(t, after, "link:reset", []byte("x")))[1:5]; !bytes.Equal(id, sum[:4]) {
		t.Errorf("key id = %x, want the new key's %x", id, sum[:4])
	}

	// Text from the replaced key stops opening.
	if _, err := after.Decrypt("link:reset", s); !isErrDecrypt(err) {
		t.Errorf("Decrypt of the replaced key's text = %v, want ErrDecrypt", err)
	}
}

// TestLayout checks the message bytes: version, key id, nonce, ciphertext
// and tag.
func TestLayout(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(9)})
	sum := sha256.Sum256(raw(9))
	for _, n := range []int{0, 1, 15, 16, 17, 1000} {
		s := encrypt(t, k, "db:users.email", make([]byte, n))

		// The text is base64url without padding.
		if strings.ContainsAny(s, "+/=") {
			t.Errorf("text %q is not base64url without padding", s)
		}

		// Check each part.
		msg := decode(t, s)
		if want := 1 + 4 + 12 + n + 16; len(msg) != want {
			t.Fatalf("plain %d bytes: message is %d bytes, want %d", n, len(msg), want)
		}

		if msg[0] != 1 {
			t.Errorf("version = %d, want 1", msg[0])
		}

		if !bytes.Equal(msg[1:5], sum[:4]) {
			t.Errorf("key id = %x, want %x", msg[1:5], sum[:4])
		}
	}
}

// TestBitFlip checks that a flipped bit in any part of a message fails.
func TestBitFlip(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})
	msg := decode(t, encrypt(t, k, "cookie:session", []byte("user=7")))

	// part names the part byte i is in.
	part := func(i int) string {
		switch {
		case i == 0:
			return "version"
		case i < 5:
			return "key id"
		case i < 17:
			return "nonce"
		case i < len(msg)-16:
			return "ciphertext"
		default:
			return "tag"
		}
	}

	// Flip each bit of each byte.
	for i := range msg {
		for bit := range 8 {
			bad := bytes.Clone(msg)
			bad[i] ^= 1 << bit
			if _, err := k.Decrypt("cookie:session", base64.RawURLEncoding.EncodeToString(bad)); !isErrDecrypt(err) {
				t.Errorf("%s byte %d bit %d flipped: Decrypt = %v, want ErrDecrypt", part(i), i, bit, err)
			}
		}
	}
}

// TestDecryptErrors checks that every failure is exactly ErrDecrypt and
// returns no bytes.
func TestDecryptErrors(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})
	s := encrypt(t, k, "cookie:session", []byte("user=7"))
	msg := decode(t, s)

	// v2 is the message with version 2.
	v2 := bytes.Clone(msg)
	v2[0] = 2

	// tampered is the message with a ciphertext byte changed.
	tampered := bytes.Clone(msg)
	tampered[17] ^= 0xff

	// truncated is the message one byte shorter than the smallest message.
	truncated := msg[:1+4+12+16-1]

	tests := []struct {
		name    string
		purpose string
		text    string
	}{
		{"tampered", "cookie:session", base64.RawURLEncoding.EncodeToString(tampered)},
		{"wrong purpose", "link:reset", s},
		{"unknown key id", "cookie:session", encrypt(t, keyring(t, crypt.Config{Key: key(2)}), "cookie:session", []byte("user=7"))},
		{"unknown version", "cookie:session", base64.RawURLEncoding.EncodeToString(v2)},
		{"bad base64", "cookie:session", "!!!!"},
		{"padded", "cookie:session", base64.URLEncoding.EncodeToString(decode(t, encrypt(t, k, "cookie:session", []byte("user=77"))))},
		{"std alphabet", "cookie:session", base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0xfb, 0xff}, 24))},
		{"line break", "cookie:session", s[:10] + "\n" + s[10:]},
		{"carriage return", "cookie:session", s[:10] + "\r" + s[10:]},
		{"trailing bits", "cookie:session", "AB"},
		{"too short", "cookie:session", base64.RawURLEncoding.EncodeToString(truncated)},
		{"head only", "cookie:session", base64.RawURLEncoding.EncodeToString(msg[:5])},
		{"empty", "cookie:session", ""},
		{"empty purpose", "", s},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := k.Decrypt(tt.purpose, tt.text)
			if !isErrDecrypt(err) {
				t.Errorf("Decrypt = %v, want exactly ErrDecrypt", err)
			}

			if got != nil {
				t.Errorf("Decrypt returned %d bytes with the error", len(got))
			}
		})
	}
}

// TestNewErrors checks that New refuses every bad key with ErrKey and never
// puts a key in the error.
func TestNewErrors(t *testing.T) {
	short := base64.StdEncoding.EncodeToString(raw(5)[:31])
	long := base64.StdEncoding.EncodeToString(append(raw(5), 5))
	url := base64.URLEncoding.EncodeToString(bytes.Repeat([]byte{0xfb, 0xff}, 16))

	tests := []struct {
		name string
		cfg  crypt.Config
		want string
	}{
		{"missing", crypt.DefaultConfig(), `crypt: Key="" must be set`},
		{"bad base64", crypt.Config{Key: config.NewSecret("not-base64!")}, "crypt: Key=[secret] is not base64"},
		{"url alphabet", crypt.Config{Key: config.NewSecret(url)}, "crypt: Key=[secret] is not base64"},
		{"no padding", crypt.Config{Key: config.NewSecret(strings.TrimRight(key(1).Reveal(), "="))}, "crypt: Key=[secret] is not base64"},
		{"short", crypt.Config{Key: config.NewSecret(short)}, "crypt: Key=[secret] is 31 bytes, not 32"},
		{"long", crypt.Config{Key: config.NewSecret(long)}, "crypt: Key=[secret] is 33 bytes, not 32"},
		{"all zeros", crypt.Config{Key: key(0)}, "crypt: Key=[secret] is all zeros"},
		{"zeros, loose trailing bits", crypt.Config{Key: config.NewSecret(strings.Repeat("A", 42) + "B=")}, "crypt: Key=[secret] is not base64"},
		{"zeros, no padding", crypt.Config{Key: config.NewSecret(strings.Repeat("A", 43))}, "crypt: Key=[secret] is not base64"},
		{"zeros, line break", crypt.Config{Key: config.NewSecret(key(0).Reveal()[:20] + "\r\n" + key(0).Reveal()[20:])}, "crypt: Key=[secret] contains whitespace"},
		{"33 zero bytes", crypt.Config{Key: config.NewSecret(strings.Repeat("A", 44))}, "crypt: Key=[secret] is 33 bytes, not 32"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k, err := crypt.New(tt.cfg)
			if !errors.Is(err, crypt.ErrKey) {
				t.Fatalf("New = %v, want ErrKey", err)
			}

			if k != nil {
				t.Error("New returned a Keyring with the error")
			}

			if err.Error() != tt.want {
				t.Errorf("New error = %q, want %q", err, tt.want)
			}
		})
	}
}

// TestNewWhitespace checks that New refuses every unicode.IsSpace rune at
// the start, middle or end of Key.
func TestNewWhitespace(t *testing.T) {
	for r := range rune(utf8.MaxRune + 1) {
		if !unicode.IsSpace(r) {
			continue
		}

		sp, k := string(r), key(1).Reveal()
		for _, bad := range []string{sp + k, k[:20] + sp + k[20:], k + sp} {
			if _, err := crypt.New(crypt.Config{Key: config.NewSecret(bad)}); err == nil || err.Error() != "crypt: Key=[secret] contains whitespace" {
				t.Errorf("Key with %U: New = %v, want whitespace", r, err)
			}
		}
	}
}

// TestNewKey checks that NewKey gives fresh 32-byte keys New accepts.
func TestNewKey(t *testing.T) {
	a, b := crypt.NewKey(), crypt.NewKey()
	if a == b {
		t.Fatalf("NewKey gave %q twice", a)
	}

	for _, s := range []string{a, b} {
		if n, err := base64.StdEncoding.DecodeString(s); err != nil || len(n) != 32 {
			t.Errorf("NewKey = %q: %d bytes, %v", s, len(n), err)
		}

		k := keyring(t, crypt.Config{Key: config.NewSecret(s)})
		if got, err := k.Decrypt("p", encrypt(t, k, "p", []byte("x"))); err != nil || string(got) != "x" {
			t.Errorf("round trip with NewKey = %q, %v", got, err)
		}
	}
}

// TestKeyNotPrinted checks that fmt does not print the key bytes of a
// Keyring.
func TestKeyNotPrinted(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(0xab)})
	for _, verb := range []string{"%v", "%+v", "%#v", "%x", "%s", "%d"} {
		out := fmt.Sprintf(verb, k)
		for _, leak := range []string{fmt.Sprintf("%x", raw(0xab)), fmt.Sprintf("%d", raw(0xab)[:4]), fmt.Sprintf("%v", raw(0xab)[:4]), strings.Repeat(fmt.Sprintf("%d ", 0xab), 4)} {
			if strings.Contains(out, leak) {
				t.Errorf("%s printed key bytes: %s", verb, out)
			}
		}
	}
}

// TestConcurrent checks that many goroutines can use one Keyring at once.
func TestConcurrent(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})
	other := encrypt(t, keyring(t, crypt.Config{Key: key(2)}), "p", []byte("other"))

	// Encrypt and decrypt from many goroutines.
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := range errs {
		wg.Go(func() {
			for j := range 100 {
				plain := fmt.Appendf(nil, "%d/%d", i, j)
				s, err := k.Encrypt("p", plain)
				if err != nil {
					errs[i] = err
					return
				}

				got, err := k.Decrypt("p", s)
				if err != nil || !bytes.Equal(got, plain) {
					errs[i] = fmt.Errorf("round trip %s = %q, %v", plain, got, err)
					return
				}

				if _, err := k.Decrypt("p", other); !isErrDecrypt(err) {
					errs[i] = fmt.Errorf("other key's text: %v, want ErrDecrypt", err)
					return
				}
			}
		})
	}

	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		t.Error(err)
	}
}

// TestZeroKeyring checks that a nil or zero Keyring fails without a panic.
func TestZeroKeyring(t *testing.T) {
	s := encrypt(t, keyring(t, crypt.Config{Key: key(1)}), "p", []byte("x"))
	for name, k := range map[string]*crypt.Keyring{"nil": nil, "zero": {}} {
		// Encrypt fails with ErrKey.
		if _, err := k.Encrypt("p", []byte("x")); !errors.Is(err, crypt.ErrKey) {
			t.Errorf("%s Encrypt = %v, want ErrKey", name, err)
		}

		// Decrypt fails with ErrDecrypt.
		if _, err := k.Decrypt("p", s); !isErrDecrypt(err) {
			t.Errorf("%s Decrypt = %v, want ErrDecrypt", name, err)
		}
	}
}

// TestConfigNotPrinted checks that printing, logging or encoding a Config,
// alone, by pointer or inside an app config, never shows a key.
func TestConfigNotPrinted(t *testing.T) {
	cfg := crypt.Config{Key: key(0xab)}
	keys := []string{cfg.Key.Reveal()}

	// app is an app config that holds a Config.
	type app struct {
		Name  string
		Crypt crypt.Config
	}

	values := []any{cfg, &cfg, cfg.Key, app{"shop", cfg}, &app{"shop", cfg}}

	// Print each with each fmt verb.
	var outs []string
	for _, v := range values {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%q", "%x", "%X", "%d"} {
			outs = append(outs, fmt.Sprintf(verb, v))
		}

		// Encode it as JSON.
		j, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("json.Marshal(%T): %v", v, err)
		}

		outs = append(outs, string(j))

		// Log it with slog, as text and as JSON.
		var b bytes.Buffer
		slog.New(slog.NewTextHandler(&b, nil)).Info("boot", "cfg", v)
		slog.New(slog.NewJSONHandler(&b, nil)).Info("boot", "cfg", v)
		outs = append(outs, b.String())
	}

	for _, out := range outs {
		if !strings.Contains(out, "[secret]") {
			t.Errorf("printed Config has no [secret]: %s", out)
		}

		for _, k := range keys {
			if strings.Contains(out, k) {
				t.Errorf("printed Config shows a key: %s", out)
			}
		}
	}
}

// TestEmptyPurpose checks that Encrypt refuses the empty purpose. Decrypt's
// refusal is in TestDecryptErrors.
func TestEmptyPurpose(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})
	if _, err := k.Encrypt("", []byte("x")); !errors.Is(err, crypt.ErrKey) || err.Error() != "crypt: bad key: empty purpose" {
		t.Errorf("Encrypt with no purpose = %v, want ErrKey: empty purpose", err)
	}
}

// TestMaxText checks both edges of MaxText: the longest plain Encrypt takes
// makes text of MaxText that decrypts, and anything longer is refused.
func TestMaxText(t *testing.T) {
	k := keyring(t, crypt.Config{Key: key(1)})

	// The longest plain: its message encodes to exactly MaxText.
	s := encrypt(t, k, "p", make([]byte, maxPlain))
	if len(s) != crypt.MaxText {
		t.Fatalf("text of the longest plain is %d long, want %d", len(s), crypt.MaxText)
	}

	if got, err := k.Decrypt("p", s); err != nil || len(got) != maxPlain {
		t.Fatalf("Decrypt of MaxText = %d bytes, %v", len(got), err)
	}

	// One byte more is refused by Encrypt.
	if _, err := k.Encrypt("p", make([]byte, maxPlain+1)); err == nil || err.Error() != fmt.Sprintf("crypt: encrypt: %d bytes of plain make text longer than MaxText", maxPlain+1) {
		t.Errorf("Encrypt of a byte over the limit = %v, want the MaxText error", err)
	}

	// Text over MaxText, counted in bytes, is refused before it is decoded.
	for name, long := range map[string]string{
		"one more":   s + "A",
		"multi-byte": strings.Repeat("\u00e9", crypt.MaxText/2) + "A",
		"double":     s + s,
	} {
		if _, err := k.Decrypt("p", long); !isErrDecrypt(err) {
			t.Errorf("%s: Decrypt over MaxText = %v, want ErrDecrypt", name, err)
		}

		if n := testing.AllocsPerRun(10, func() { k.Decrypt("p", long) }); n != 0 {
			t.Errorf("%s: Decrypt over MaxText made %v allocations, want 0", name, n)
		}
	}

	// Text at or just under MaxText that is not a whole message fails.
	for name, bad := range map[string]string{
		"multi-byte at MaxText": strings.Repeat("\u00e9", crypt.MaxText/2),
		"line break at MaxText": s[:crypt.MaxText-1] + "\n",
		"one short":             s[:crypt.MaxText-1],
		"two short":             s[:crypt.MaxText-2],
		"three short":           s[:crypt.MaxText-3],
	} {
		if _, err := k.Decrypt("p", bad); !isErrDecrypt(err) {
			t.Errorf("%s: Decrypt = %v, want ErrDecrypt", name, err)
		}
	}
}

// appKeys is the app field that carries the key, as an app declares it.
type appKeys struct {
	AppKey config.Secret `env:"APP_KEY"`
}

// TestConfigParse checks that a key loaded by config from the environment
// makes a keyring that decrypts what the same key encrypted.
func TestConfigParse(t *testing.T) {
	// Load APP_KEY.
	app, err := config.Parse[appKeys]([]string{"APP_KEY=" + key(1).Reveal()})
	if err != nil || app.AppKey != key(1) {
		t.Fatalf("Parse = %v", err)
	}

	// Encrypt with the same key, then decrypt with the loaded one.
	text, err := keyring(t, crypt.Config{Key: key(1)}).Encrypt("p", []byte("v"))
	if err != nil {
		t.Fatal(err)
	}

	if got, err := keyring(t, crypt.Config{Key: app.AppKey}).Decrypt("p", text); err != nil || string(got) != "v" {
		t.Fatalf("Decrypt = %q, %v", got, err)
	}
}
