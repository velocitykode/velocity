package velocity

import (
	"context"
	"errors"
	"fmt"
	"os"

	"go.vel.build/velocity/config"
	"go.vel.build/velocity/db"
)

// errNoDB is the error of a db command on an app without a database.
var errNoDB = errors.New("set DB_URL")

// dbMigrations returns the migration files in DBMigrations on app.DB, or
// errNoDB. Their Close is never called: the app closes its DB.
func (a *App) dbMigrations(cmd string) (*db.Migrations, error) {
	if a.DB == nil {
		return nil, fmt.Errorf("%s: the app has no database: %w", cmd, errNoDB)
	}

	// The folder must be there; os.DirFS names no path in its errors.
	if _, err := os.Stat(a.migrations); err != nil {
		return nil, fmt.Errorf("%s: no migrations folder: %w; set DB_MIGRATIONS", cmd, err)
	}

	d := a.DB

	return db.NewMigrations(func(context.Context) (*db.DB, error) { return d, nil }, os.DirFS(a.migrations)), nil
}

// dbMigrate runs db migrate: the pending files, each logged.
func dbMigrate(ctx context.Context, app *App, _ Input) error {
	m, err := app.dbMigrations("db migrate")
	if err != nil {
		return err
	}

	return m.Migrate(ctx, app.Log)
}

// dbStatus runs db status: each file as ran, changed or pending.
func dbStatus(ctx context.Context, app *App, in Input) error {
	m, err := app.dbMigrations("db status")
	if err != nil {
		return err
	}

	return m.Status(ctx, in.Out)
}

// SeedCommand returns db seed, which runs seed on app.DB in one transaction
// once every migration ran, and writes seeded. Outside a source checkout,
// as on a server, it refuses with a usage error unless given --force. It
// panics when seed is nil.
func SeedCommand(seed db.Seed) Command {
	if seed == nil {
		panic("velocity: SeedCommand with a nil seed")
	}

	return Command{
		Group: "db", Name: "seed", Help: "Add the sample rows, once migrations ran.",
		Flags: []Flag{{Name: "force", Help: "Run outside a source checkout, as on a server."}},
		Run: func(ctx context.Context, app *App, in Input) error {
			if !config.Checkout() && !in.Bool("force") {
				return fmt.Errorf("%w: db: seed refuses to run outside a source checkout; pass --force", ErrUsage)
			}

			m, err := app.dbMigrations("db seed")
			if err != nil {
				return err
			}

			return m.Seed(ctx, seed, in.Out)
		},
	}
}
