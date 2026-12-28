package postgres_test

import (
	"testing"

	"go.vel.build/velocity/db/internal/dbtest"
)

// TestSuite runs the suite both engines pass.
func TestSuite(t *testing.T) { dbtest.Run(t, each) }
