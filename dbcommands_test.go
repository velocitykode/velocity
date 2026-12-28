package velocity

import (
	"context"
	"errors"
	"testing"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
)

// TestDBCommandsNoDB checks that db migrate, db status and db seed on an app
// without a database name DB_URL.
func TestDBCommandsNoDB(t *testing.T) {
	fakeOut(t)
	seed := SeedCommand(func(context.Context, *db.Tx) error { return nil })
	for _, args := range [][]string{{"db", "migrate"}, {"db", "status"}, {"db", "seed", "--force"}} {
		err, ran, _ := run(t, &App{}, args, seed)
		if !ran || !errors.Is(err, errNoDB) || err.Error() != args[0]+" "+args[1]+": the app has no database: set DB_URL" {
			t.Errorf("%s = %v, ran %v", args, err, ran)
		}
	}
}

// TestSeedRefuses checks that db seed outside a source checkout is a usage
// error that runs no seed, and that SeedCommand refuses a nil seed.
func TestSeedRefuses(t *testing.T) {
	t.Chdir(t.TempDir())
	if config.Checkout() {
		t.Skip("the temp folder is inside a source checkout")
	}

	fakeOut(t)
	ran := false
	seed := SeedCommand(func(context.Context, *db.Tx) error { ran = true; return nil })
	err, _, _ := run(t, &App{}, []string{"db", "seed"}, seed)
	if !errors.Is(err, ErrUsage) || err.Error() != "velocity: bad usage: db: seed refuses to run outside a source checkout; pass --force" || ran {
		t.Fatalf("db seed = %v, ran %v; want the usage error", err, ran)
	}

	if s := SeedCommand(func(context.Context, *db.Tx) error { return nil }); s.Group != "db" || s.Name != "seed" || len(s.Flags) != 1 || s.Flags[0].Name != "force" {
		t.Fatalf("SeedCommand = %+v", s)
	}

	defer func() {
		if recover() != "velocity: SeedCommand with a nil seed" {
			t.Fatal("SeedCommand(nil) did not panic")
		}
	}()

	SeedCommand(nil)
}
