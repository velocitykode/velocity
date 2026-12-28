package db

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// Seed adds the app's sample rows, such as a demo user, inside the one
// transaction Migrations.Seed runs it in. It usually calls factories' Create
// and CreateN with tx.
type Seed func(ctx context.Context, tx *Tx) error

// Seed runs s in one transaction, once every migration in m ran and none
// changed, then writes seeded to w.
func (m *Migrations) Seed(ctx context.Context, s Seed, w io.Writer) error {
	d, err := m.conn(ctx)
	if err != nil {
		return err
	}

	// The tables must be the ones the files make.
	files, err := Status(ctx, d, m.fsys)
	if err != nil {
		return err
	}

	pending := 0
	for _, f := range files {
		switch {
		case f.Changed:
			return fmt.Errorf("%w: %s changed after it ran", ErrChanged, f.Name)
		case !f.Ran:
			pending++
		}
	}

	switch {
	case pending == 1:
		return errors.New("db: 1 pending migration; run db migrate")
	case pending > 1:
		return fmt.Errorf("db: %d pending migrations; run db migrate", pending)
	}

	// Add the rows, all or none.
	if err := d.Tx(ctx, func(tx *Tx) error { return s(ctx, tx) }); err != nil {
		return err
	}

	_, err = fmt.Fprintln(w, "seeded")

	return err
}
