package mcptest

import (
	"database/sql/driver"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
)

// Fragments of the statements the faults pick, each named for what the
// statement does.
const (
	begin        = `BEGIN`
	byID         = `FROM mcp_approvals WHERE id = $1 AND server = $2 AND owner = $3`
	byKey        = `FROM mcp_approvals WHERE call_key = $1 AND server`
	pendingRows  = `ORDER BY created_at DESC, id DESC LIMIT $4`
	insertRow    = `INSERT INTO mcp_approvals`
	claimRow     = `AND created_at = $6`
	finishRow    = `AND run_id = $6`
	failRow      = `SET state = 'failed', result`
	settleRow    = `AND owner = $6 AND state = 'running'`
	countRows    = `SELECT COUNT(*) FROM mcp_approvals WHERE server`
	trimRows     = `DELETE FROM mcp_approvals WHERE id IN`
	ledger       = `CREATE TABLE IF NOT EXISTS velocity_migrations`
	keepDigest   = `INSERT INTO mcp_agent_digests (pause_id, call_id, digest, created_at) VALUES ($1`
	readDigest   = `SELECT digest FROM`
	pruneDigests = `DELETE FROM mcp_agent_digests WHERE created_at`
	insertPause  = `INSERT INTO ai_pauses`
	listDigests  = `SELECT call_id FROM mcp_agent_digests`
	oldDigest    = `SET digest = 'old'`
	staleDigest  = `VALUES ('old'`
	insertKey    = `INSERT INTO api_keys`
	ownTable     = `CREATE TABLE mcp_approvals (id text`
	anyTable     = `SELECT 1 FROM mcp_approvals WHERE 1 = 0`
	mcpColumns   = `SELECT id, call_key`
	readPause    = `FROM ai_pauses WHERE id = $1`
	readKey      = `FROM api_keys WHERE id = $1`
	listIDs      = `SELECT id FROM mcp_approvals`
	rawClaim     = `UPDATE mcp_approvals SET state = 'running', run_id = $1, claimed_at = $2 WHERE id = $3`
)

// errFault is the error a failing statement returns.
var errFault = errors.New("fake: fault")

// fail makes a statement return errFault.
func fail(string, []driver.Value, func() answer) answer { return answer{err: errFault} }

// lose makes a write report one row changed while changing nothing, and a
// read find no rows.
func lose(q string, _ []driver.Value, next func() answer) answer {
	if strings.HasPrefix(q, "SELECT") {
		a := next()
		a.rows = nil

		return a
	}

	return answer{n: 1}
}

// hide makes a statement run but report no rows changed and none found.
func hide(_ string, _ []driver.Value, next func() answer) answer {
	a := next()
	a.n, a.rows = 0, nil

	return a
}

// at returns a hook that does wrong to the nth statement holding sql,
// counted from 1, and runs every other statement as it is.
func at(sql string, nth int, wrong hook) hook {
	var seen atomic.Int64

	return func(q string, args []driver.Value, next func() answer) answer {
		if !strings.Contains(q, sql) || int(seen.Add(1)) != nth {
			return next()
		}

		return wrong(q, args, next)
	}
}

// ofRow returns a hook that does wrong to each statement holding sql on
// the nth row inserted, whose ID is the statement's third argument.
func ofRow(nth int, sql string, wrong hook) hook {
	var inserted atomic.Int64
	var id atomic.Value

	return func(q string, args []driver.Value, next func() answer) answer {
		switch {
		case strings.Contains(q, insertRow):
			if int(inserted.Add(1)) == nth {
				id.Store(args[0])
			}
		case strings.Contains(q, sql) && len(args) > 2 && args[2] == id.Load():
			return wrong(q, args, next)
		}

		return next()
	}
}

// storeCase is one test of the suite on a store that gets one statement
// wrong, and the messages the test must report, each by its start.
type storeCase struct {
	test string
	h    hook
	want []string
}

// storeCases returns the cases of TestStoreFaults, each with new hooks,
// commented with the line of the suite it reaches.
func storeCases() []storeCase {
	return []storeCase{
		{"Restart", at(ledger, 1, fail), []string{"fake: fault"}},                             // agent.go:75
		{"Agent", at(listDigests, 1, fail), []string{"fake: fault"}},                          // agent.go:88
		{"Agent", at(pruneDigests, 1, fail), []string{"run = "}},                              // agent.go:152
		{"Agent", at(readPause, 1, fail), []string{"resume = fake: fault"}},                   // agent.go:162
		{"Agent", at(keepDigest, 1, lose), []string{"at the pause: 0 digests, 0 runs"}},       // agent.go:172
		{"Agent", at(readDigest, 1, fail), []string{"resumed = \"done\", 0 runs, 1 digests"}}, // agent.go:176
		{"Agent", at(oldDigest, 1, fail), []string{"fake: fault"}},                            // agent.go:183
		{"Agent", at(readDigest, 2, fail), []string{"changed: 1 runs, 1 digests, "}},          // agent.go:191
		{"Agent", at(staleDigest, 1, fail), []string{"fake: fault"}},                          // agent.go:196
		{"Agent", at(pruneDigests, 2, lose), []string{"after the prune: 2 digests"}},          // agent.go:202
		{"Agent", at(keepDigest, 4, fail), []string{"two calls: "}},                           // agent.go:214
		{"Agent", at(readPause, 5, fail), []string{"two resumed: "}},                          // agent.go:225
		{"Agent", at(keepDigest, 6, fail), []string{""}},                                      // agent.go:238
		{"Agent", at(keepDigest, 7, fail), []string{"retried: "}},                             // agent.go:243
		{"Agent", at(oldDigest, 2, fail), []string{"fake: fault"}},                            // agent.go:247
		{"Agent", at(readPause, 7, fail), []string{"older pause: fake: fault, 0 runs"}},       // agent.go:253
		{"Agent", at(readDigest, 5, fail), []string{"newer pause: "}},                         // agent.go:257
		{"Restart", at(insertKey, 1, fail), []string{"apikey: create: fake: fault"}},          // agent.go:275
		{"Restart", at(readKey, 1, fail), []string{"mcp: HTTP 500 Internal Server Error"}},    // agent.go:303
		{"Cap", at(ledger, 1, fail), []string{"fake: fault"}},                                 // mcptest.go:143
		{"Cap", at(byKey, 1, fail), []string{"not a waiting answer: "}},                       // mcptest.go:337
		{"Keyed", at(byID, 2, fail), []string{"fake: fault"}},                                 // mcptest.go:348
		{"Table", at(mcpColumns, 1, fail), []string{"mcp table: this database already has a table named mcp_approvals that mcp did not make: it lacks mcp's columns. Rename that table, then run mcp table again; not"}}, // mcptest.go:372
		{"Table", at(ownTable, 1, fail), []string{"fake: fault"}},                                     // mcptest.go:382
		{"Table", at(anyTable, 3, fail), []string{"Table on a clash = <nil>"}},                        // mcptest.go:387
		{"Ask", at(insertRow, 1, lose), []string{"second try = "}},                                    // mcptest.go:405
		{"Ask", at(byID, 1, fail), []string{"fake: fault"}},                                           // mcptest.go:415
		{"Ask", at(pendingRows, 1, fail), []string{"pending = "}},                                     // mcptest.go:425
		{"Ask", at(byID, 2, fail), []string{"u2 approval = fake: fault"}},                             // mcptest.go:433
		{"Ask", at(byID, 3, fail), []string{"u2 decide = fake: fault"}},                               // mcptest.go:437
		{"Ask", at(insertRow, 1, hide), []string{"asked = "}},                                         // mcptest.go:449
		{"Cap", at(byKey, 7, fail), []string{"over the cap = "}},                                      // mcptest.go:461
		{"Cap", at(pendingRows, 1, fail), []string{"pending = 0"}},                                    // mcptest.go:465
		{"Cap", at(byKey, 9, fail), []string{"oversize = "}},                                          // mcptest.go:470
		{"URL", at(byKey, 1, fail), []string{"url answer = "}},                                        // mcptest.go:565
		{"URL", at(insertRow, 1, lose), []string{"retry = "}},                                         // mcptest.go:571
		{"Keyed", at(byID, 1, fail), []string{"fake: fault"}},                                         // mcptest.go:591
		{"Keyed", at(claimRow, 1, lose), []string{"run = 1 "}},                                        // mcptest.go:595
		{"Keyed", at(byKey, 4, fail), []string{"retry = "}},                                           // mcptest.go:601
		{"Keyed", at(byID, 3, fail), []string{"second Decide = fake: fault"}},                         // mcptest.go:611
		{"Keyed", at(byID, 4, fail), []string{"fake: fault"}},                                         // mcptest.go:618
		{"Keyed", at(byKey, 8, fail), []string{"quick = "}},                                           // mcptest.go:622
		{"Unkeyed", at(byID, 1, fail), []string{"fake: fault"}},                                       // mcptest.go:630
		{"Unkeyed", at(claimRow, 1, lose), []string{"first retry = "}},                                // mcptest.go:640
		{"Unkeyed", at(byID, 3, fail), []string{"old Approval = "}},                                   // mcptest.go:651
		{"Unkeyed", at(byID, 4, fail), []string{"old Decide = fake: fault, ran 1"}},                   // mcptest.go:655
		{"Unkeyed", at(pendingRows, 1, fail), []string{"pending = "}},                                 // mcptest.go:659
		{"Live", at(byID, 1, fail), []string{"session with no check: Decide = fake: fault"}},          // mcptest.go:681
		{"Live", at(failRow, 1, lose), []string{"session with no check: state waiting, ran 0"}},       // mcptest.go:685
		{"Live", at(byKey, 3, fail), []string{"session with no check: retry = "}},                     // mcptest.go:690
		{"Live", at(byID, 13, fail), []string{"Decide = fake: fault"}},                                // mcptest.go:699
		{"Live", at(byID, 15, fail), []string{"fake: fault"}},                                         // mcptest.go:707
		{"Authorize", at(byID, 1, fail), []string{"Decide = fake: fault"}},                            // mcptest.go:730
		{"Authorize", at(byKey, 3, fail), []string{"retry = "}},                                       // mcptest.go:735
		{"Deny", at(byID, 1, fail), []string{"fake: fault"}},                                          // mcptest.go:743
		{"Deny", at(byKey, 3, fail), []string{"denied = "}},                                           // mcptest.go:747
		{"Deny", at(byID, 2, fail), []string{"fake: fault"}},                                          // mcptest.go:766
		{"Deny", at(byKey, 6, fail), []string{"denied = "}},                                           // mcptest.go:770
		{"InDoubt", at(rawClaim, 1, fail), []string{"fake: fault"}},                                   // mcptest.go:835
		{"Races", at(byID, 1, fail), []string{"Decides = "}},                                          // mcptest.go:862
		{"Races", at(byID, 3, fail), []string{"lost claim = fake: fault"}},                            // mcptest.go:871
		{"Races", at(failRow, 1, fail), []string{"lost denial = fake: fault"}},                        // mcptest.go:879
		{"Races", at(byID, 5, fail), []string{"fake: fault"}},                                         // mcptest.go:886
		{"Races", ofRow(4, claimRow, lose), []string{"lost take = "}},                                 // mcptest.go:891
		{"InDoubt", at(byKey, 3, fail), []string{"in doubt = "}},                                      // mcptest.go:904
		{"InDoubt", at(byID, 1, fail), []string{"Decide = fake: fault"}},                              // mcptest.go:908
		{"InDoubt", at(byID, 2, fail), []string{"early Settle = fake: fault"}},                        // mcptest.go:914
		{"InDoubt", at(byID, 3, fail), []string{"lost Settle = fake: fault"}},                         // mcptest.go:922
		{"InDoubt", at(byID, 4, fail), []string{"fake: fault"}},                                       // mcptest.go:926
		{"InDoubt", at(byKey, 4, fail), []string{"settled = "}},                                       // mcptest.go:930
		{"InDoubt", at(byID, 6, fail), []string{"second Settle = fake: fault"}},                       // mcptest.go:934
		{"InDoubt", at(byID, 7, fail), []string{"fake: fault"}},                                       // mcptest.go:942
		{"InDoubt", at(byID, 8, fail), []string{"state = "}},                                          // mcptest.go:946
		{"InDoubt", at(byID, 9, fail), []string{"Settle waiting = fake: fault"}},                      // mcptest.go:952
		{"InDoubt", at(byID, 10, fail), []string{"Settle missing = fake: fault"}},                     // mcptest.go:956
		{"Expiry", at(byID, 1, fail), []string{"Approval = fake: fault"}},                             // mcptest.go:970
		{"Expiry", at(byID, 2, fail), []string{"Decide = fake: fault"}},                               // mcptest.go:974
		{"Expiry", at(byID, 3, fail), []string{"Settle = fake: fault"}},                               // mcptest.go:978
		{"Expiry", at(listIDs, 3, fail), []string{"rows = "}},                                         // mcptest.go:994
		{"Expiry", at(insertRow, 1, lose), []string{"asked = "}},                                      // mcptest.go:999
		{"Elsewhere", at(byID, 1, fail), []string{"Decide = fake: fault"}},                            // mcptest.go:1010
		{"Elsewhere", at(byID, 3, fail), []string{"Settle = fake: fault"}},                            // mcptest.go:1021
		{"Elsewhere", at(byID, 4, fail), []string{"fake: fault"}},                                     // mcptest.go:1026
		{"Elsewhere", at(byID, 5, fail), []string{"other server = fake: fault"}},                      // mcptest.go:1031
		{"DBErrors", at(byID, 1, fail), []string{"SET state = 'failed': err = fake: fault"}},          // mcptest.go:1057
		{"DBErrors", at(byID, 5, fail), []string{"fake: fault"}},                                      // mcptest.go:1066
		{"DBErrors", at(claimRow, 2, lose), []string{"AND created_at = $4: call = "}},                 // mcptest.go:1084
		{"Changed", at(begin, 3, fail), []string{"fake: fault"}},                                      // mcptest.go:1097
		{"Gate", at(byID, 1, fail), []string{"Decide with Allow refusing = fake: fault"}},             // mcptest.go:1109
		{"Gate", at(failRow, 1, lose), []string{"state waiting, ran 0"}},                              // mcptest.go:1113
		{"Gate", at(byKey, 3, fail), []string{"retry = "}},                                            // mcptest.go:1118
		{"Gate", at(byID, 3, fail), []string{"Decide with Allow failing = fake: fault"}},              // mcptest.go:1125
		{"Gate", at(byID, 5, fail), []string{"Decide without the scopes = fake: fault"}},              // mcptest.go:1137
		{"Gate", at(failRow, 2, lose), []string{"state waiting, ran 0"}},                              // mcptest.go:1141
		{"Gate", at(byKey, 6, fail), []string{"retry = "}},                                            // mcptest.go:1145
		{"Credential", at(byID, 1, fail), []string{"approver sees "}},                                 // mcptest.go:1172
		{"Credential", at(byID, 2, fail), []string{"fake: fault"}},                                    // mcptest.go:1176
		{"Credential", at(insertRow, 2, lose), []string{"callId \"\": second credential = "}},         // mcptest.go:1180
		{"Credential", at(byKey, 6, fail), []string{"callId \"\": first credential = "}},              // mcptest.go:1184
		{"Credential", at(byID, 5, fail), []string{"Decide = fake: fault, ran as "}},                  // mcptest.go:1197
		{"Credential", at(byID, 6, fail), []string{"Decide of the revoked credential = fake: fault"}}, // mcptest.go:1201
		{"Unknown", at(byID, 1, fail), []string{"slow: Decide = fake: fault"}},                        // mcptest.go:1214
		{"Unknown", at(claimRow, 1, lose), []string{"slow: state waiting"}},                           // mcptest.go:1218
		{"Unknown", at(byKey, 3, fail), []string{"slow: retry = "}},                                   // mcptest.go:1222
		{"Unknown", at(byID, 3, fail), []string{"slow: Settle = fake: fault"}},                        // mcptest.go:1227
		{"Lapse", at(byID, 1, fail), []string{"Decide = fake: fault, ran 0"}},                         // mcptest.go:1242
		{"Lapse", at(byKey, 3, fail), []string{"escaped size = "}},                                    // mcptest.go:1248
		{"Stored", at(byID, 1, fail), []string{"input = "}},                                           // mcptest.go:1262
		{"Stored", at(byID, 2, fail), []string{"Decide = fake: fault"}},                               // mcptest.go:1270
		{"Stored", at(claimRow, 1, lose), []string{"state waiting"}},                                  // mcptest.go:1274
		{"Stored", at(byID, 4, fail), []string{"Decide on a replaced row = fake: fault"}},             // mcptest.go:1284
	}
}

// TestStoreFaults checks that each test of the suite notices a store that
// fails, loses or hides one statement.
func TestStoreFaults(t *testing.T) {
	for _, c := range storeCases() {
		// Each case runs its test on new databases with the case's hook.
		s := start(t, fakeOpen(fakeScheme, c.h))
		if got := record(t, s.tests()[c.test]); !prefixed(got, c.want) {
			t.Errorf("%s: got %q, want %q", c.test, got, c.want)
		}
	}
}
