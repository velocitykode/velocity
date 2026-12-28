package hash_test

import (
	"errors"
	"fmt"

	"go.vel.build/velocity/hash"
)

// A stored hash matches its password and no other.
func Example() {
	h, err := hash.New(hash.DefaultConfig())
	if err != nil {
		panic(err)
	}

	stored, err := h.Make("correct horse battery staple")
	if err != nil {
		panic(err)
	}

	fmt.Println(h.Check("correct horse battery staple", stored))
	fmt.Println(h.Check("Tr0ub4dor&3", stored))
	// Output:
	// <nil>
	// hash: password does not match
}

// At login, check the password, then redo a hash made at an older cost.
func ExampleHasher_NeedsRehash() {
	old, _ := hash.New(hash.Config{Iterations: 100_000})
	stored, _ := old.Make("pw")

	h, _ := hash.New(hash.DefaultConfig())
	if err := h.Check("pw", stored); err != nil {
		fmt.Println("login refused")

		return
	}

	if h.NeedsRehash(stored) {
		stored, _ = h.Make("pw")
		fmt.Println("rehashed:", !h.NeedsRehash(stored))
	}
	// Output:
	// rehashed: true
}

// Any error from Check is a failed login; the kind says why.
func ExampleHasher_Check() {
	h, _ := hash.New(hash.DefaultConfig())
	err := h.Check("pw", "$2y$10$abcdefghijklmnopqrstuu5Wd1qRIbW7Lx6yqC7Gz0rZ1nS8wGq")
	fmt.Println(errors.Is(err, hash.ErrAlgorithm))
	// Output:
	// true
}
