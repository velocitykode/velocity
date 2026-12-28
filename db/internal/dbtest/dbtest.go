// Package dbtest is the suite both db engines pass. Only the drivers'
// tests import it.
package dbtest

import (
	"testing"

	"go.vel.build/velocity/db"
)

// Each runs fn as a subtest named after the engine, on a fresh database.
type Each func(t *testing.T, fn func(t *testing.T, d *db.DB))

// T is the part of *testing.T the suite uses, so the suite's own tests can
// record its failures.
type T interface {
	testing.TB

	// Run runs f as a subtest named name.
	Run(name string, f func(t T)) bool
}

// EachT is Each for a T.
type EachT func(t T, fn func(t T, d *db.DB))

// Test is one test of the suite.
type Test func(t T, each EachT)

// At is the time the suite writes, and AtUTC the time both engines read
// back, for an engine's own tests.
var At, AtUTC = at, atUTC

// Run runs the suite, each test as a subtest, on the databases each opens.
func Run(t *testing.T, each Each) {
	for name, run := range Tests() {
		t.Run(name, func(t *testing.T) {
			run(tt{t}, func(_ T, fn func(t T, d *db.DB)) {
				each(t, func(t *testing.T, d *db.DB) { fn(tt{t}, d) })
			})
		})
	}
}

// Tests returns the suite's tests by name.
func Tests() map[string]Test {
	return map[string]Test{
		"QueryStruct":         testQueryStruct,
		"QuerySubsetAnyOrder": testQuerySubsetAnyOrder,
		"QueryNoRows":         testQueryNoRows,
		"QueryColumns":        testQueryColumns,
		"QueryNullable":       testQueryNullable,
		"QueryValues":         testQueryValues,
		"QueryScanError":      testQueryScanError,
		"QuerySQLError":       testQuerySQLError,
		"ErrorValues":         testErrorValues,
		"QueryEmbedded":       testQueryEmbedded,
		"Exec":                testExec,
		"Errors":              testErrors,
		"Tx":                  testTx,
		"TxCanceled":          testTxCanceled,
		"TxConcurrent":        testTxConcurrent,
		"Placeholders":        testPlaceholders,
		"Engine":              testEngine,
		"Migrate":             testMigrate,
		"MigrateChanged":      testMigrateChanged,
		"MigrateFails":        testMigrateFails,
		"MigrateConcurrent":   testMigrateConcurrent,
		"MigrateCommitFails":  testMigrateCommitFails,
		"MigrateBadLedger":    testMigrateBadLedger,
		"MigrateOldLedger":    testMigrateOldLedger,
		"MigrateTwoLedgers":   testMigrateTwoLedgers,
		"MigrateTxStatement":  testMigrateTxStatement,
		"MigrateDone":         testMigrateDone,
		"Migrations":          testMigrations,
		"MigrateRaced":        testMigrateRaced,
		"MigrateRacedSame":    testMigrateRacedSame,
		"Factory":             testFactory,
		"FactoryInTestTx":     testFactoryInTestTx,
		"Vector":              testVector,
	}
}

// tt is a *testing.T as a T.
type tt struct{ *testing.T }

// Run runs f as a subtest named name.
func (t tt) Run(name string, f func(t T)) bool {
	return t.T.Run(name, func(t *testing.T) { f(tt{t}) })
}
