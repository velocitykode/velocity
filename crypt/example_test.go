package crypt_test

import (
	"fmt"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/crypt"
)

// A value encrypted for a purpose decrypts under that purpose only.
func Example() {
	k, err := crypt.New(crypt.Config{Key: config.NewSecret("AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=")})
	if err != nil {
		panic(err)
	}

	// Encrypt a session for its cookie.
	token, err := k.Encrypt("cookie:session", []byte("user=7"))
	if err != nil {
		panic(err)
	}

	// Read it back, then try it as a reset link.
	data, err := k.Decrypt("cookie:session", token)
	fmt.Println(string(data), err)

	_, err = k.Decrypt("link:reset", token)
	fmt.Println(err)
	// Output:
	// user=7 <nil>
	// crypt: cannot decrypt
}

// A new key replaces the old one: text made with the old key stops
// opening.
func ExampleNew() {
	before, _ := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	token, _ := before.Encrypt("link:reset", []byte("user=7"))

	// Replace the key.
	after, err := crypt.New(crypt.Config{Key: config.NewSecret(crypt.NewKey())})
	if err != nil {
		panic(err)
	}

	_, err = after.Decrypt("link:reset", token)
	fmt.Println(err)

	// A short key is refused.
	_, err = crypt.New(crypt.Config{Key: config.NewSecret("c2hvcnQ=")})
	fmt.Println(err)
	// Output:
	// crypt: cannot decrypt
	// crypt: Key=[secret] is 5 bytes, not 32
}

// NewKey returns base64 of 32 random bytes, ready for APP_KEY.
func ExampleNewKey() {
	key := crypt.NewKey()
	_, err := crypt.New(crypt.Config{Key: config.NewSecret(key)})
	fmt.Println(len(key), err)
	// Output:
	// 44 <nil>
}

// A Config prints its key as [secret].
func ExampleConfig() {
	cfg := crypt.Config{Key: config.NewSecret(crypt.NewKey())}
	fmt.Printf("%+v\n", cfg)
	// Output:
	// {Key:[secret]}
}
