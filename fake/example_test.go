package fake_test

import (
	"fmt"
	"time"

	"go.vel.build/velocity/fake"
)

// A seeded Faker gives the same values on every run.
func Example() {
	f := fake.New(1)
	fmt.Println(f.Name())
	fmt.Println(f.Email(1))
	fmt.Println(f.Phone())
	fmt.Println(fake.Pick(f, "free", "pro", "team"))
	fmt.Println(f.TimeBetween(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)).Format(time.DateOnly))
	// Output:
	// Judy Ayala
	// judy.ayala1@example.test
	// +1 713 555 0115
	// team
	// 2026-03-03
}
