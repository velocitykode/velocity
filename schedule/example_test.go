package schedule_test

import (
	"fmt"
	"time"
	_ "time/tzdata"

	"go.vel.build/velocity/schedule"
)

// Example reads a spec in a zone and prints its next runs across the night
// London's clocks go forward: 01:30 does not exist, so it runs at the gap's
// end, 02:00 BST.
func Example() {
	s, err := schedule.Parse("30 1 * * *", "Europe/London")
	if err != nil {
		fmt.Println(err)
		return
	}

	next := time.Date(2027, 3, 27, 12, 0, 0, 0, time.UTC)
	for range 3 {
		next = s.Next(next)
		fmt.Println(next.Format(time.RFC3339))
	}

	// Output:
	// 2027-03-28T02:00:00+01:00
	// 2027-03-29T01:30:00+01:00
	// 2027-03-30T01:30:00+01:00
}

// ExampleParse shows the error for a spec with a field out of range.
func ExampleParse() {
	_, err := schedule.Parse("0 24 * * *", "")
	fmt.Println(err)

	// Output:
	// schedule: bad spec: cron "0 24 * * *": hour 24 is out of range 0-23
}
