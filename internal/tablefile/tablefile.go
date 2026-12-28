// Package tablefile writes the migration files of a table a framework
// package owns, such as the queue's jobs or auth/apikey's api_keys, into an
// app's migrations folder, and checks the table when the server starts.
package tablefile

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strconv"
	"strings"
)

// Step is one change to a table, as a migration file per engine.
type Step struct {
	// Postgres and SQLite are the file's SQL for each engine.
	Postgres, SQLite string
}

// Write writes into dir the steps of table its migration files lack, as
// NNNN_<table>_<step>.postgres.sql and .sqlite.sql numbered after the last
// file there, and returns the names it wrote. It never replaces a file.
func Write(dir, table string, steps []Step) ([]string, error) {
	// Open the folder; the names below never leave it.
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	// List it. A folder Root could open lists; if it did not, the steps
	// would be numbered low, and create never replaces a file.
	entries, _ := fs.ReadDir(root.FS(), ".")

	// Find the steps already there and the highest number in use.
	last, width, have := 0, 4, map[int]bool{}
	for _, e := range entries {
		name := e.Name()
		num, rest, ok := strings.Cut(name, "_")
		n, err := strconv.Atoi(num)
		if e.IsDir() || !ok || err != nil || !strings.HasSuffix(name, ".sql") {
			continue
		}

		last, width = max(last, n), max(width, len(num))
		s, ok := strings.CutPrefix(rest, table+"_")
		s, engine, _ := strings.Cut(s, ".")
		if k, err := strconv.Atoi(s); ok && err == nil && (engine == "postgres.sql" || engine == "sqlite.sql") {
			have[k] = true
		}
	}

	// Write each missing step, in order.
	var wrote []string
	for i, s := range steps {
		if have[i+1] {
			continue
		}

		last++
		base := fmt.Sprintf("%0*d_%s_%d", width, last, table, i+1)
		for _, f := range []struct{ name, sql string }{{base + ".postgres.sql", s.Postgres}, {base + ".sqlite.sql", s.SQLite}} {
			if err := create(root, f.name, f.sql); err != nil {
				return wrote, err
			}

			wrote = append(wrote, f.name)
		}
	}

	return wrote, nil
}

// create writes a new file name holding text in root; it never replaces
// one.
func create(root *os.Root, name, text string) error {
	f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}

	_, err = f.WriteString(text)

	return errors.Join(err, f.Close())
}
