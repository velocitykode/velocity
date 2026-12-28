package queue

import (
	"time"

	"go.vel.build/velocity/internal/probe"
)

// Pushed is the after event of a job Push added. The database driver emits
// it at insert, so it can name a job later rolled back; the others emit it
// after the commit.
type Pushed struct {
	// Queue and Name are the job's queue and name.
	Queue, Name string
}

// Done is the after event of a job that succeeded.
type Done struct {
	// Queue, Name and ID name the job.
	Queue, Name string
	ID          int64
	// Attempt is the try that succeeded, from 1.
	Attempt int
	// Duration is how long the try ran.
	Duration time.Duration
}

// Failed is the after event of a failed try.
type Failed struct {
	// Queue, Name and ID name the job.
	Queue, Name string
	ID          int64
	// Attempt is the try that failed, from 1.
	Attempt int
	// Duration is how long the try ran.
	Duration time.Duration
	// Kind is how it failed: error, panic, timeout or canceled, never the
	// message.
	Kind string
	// Final is true when it was the last try and the job is kept as
	// failed.
	Final bool
}

// The queue event points.
var (
	jobPushed = probe.NewAfter[Pushed](nil)
	jobDone   = probe.NewAfter[Done](nil)
	jobFailed = probe.NewAfter[Failed](nil)
)
