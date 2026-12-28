package oauthtest

import (
	"context"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.vel.build/velocity/cache"
	"go.vel.build/velocity/config"
	"go.vel.build/velocity/event"
	"go.vel.build/velocity/internal/testkit"
	"go.vel.build/velocity/oauth"
	"go.vel.build/velocity/web"
	"go.vel.build/velocity/webtest"
)

// The statements the rules pick, by words they hold; a leading = asks for
// the whole statement.
const (
	kLedger     = "CREATE TABLE IF NOT EXISTS velocity_migrations"
	kClient     = "origin FROM oauth_clients WHERE id = $1"
	kAddClient  = "INSERT INTO oauth_clients (id, name, redirect_uris, secret_hash"
	kDelClient  = "=DELETE FROM oauth_clients WHERE id = $1"
	kClientCols = "SELECT id, name, uri, logo, redirect_uris, secret_hash, origin, created_at FROM oauth_clients WHERE 1 = 0"
	kGrantCols  = "SELECT id, user_id, client_id, client_name, resource, scopes, code_hash, code_expires_at, code_challenge, redirect_uri, refresh_hash, refresh_prev_hash, refresh_replaced_at, refresh_expires_at, created_at, used_at FROM oauth_grants WHERE 1 = 0"
	kStoreGrant = "INSERT INTO oauth_grants (id, user_id, client_id, client_name"
	kCode       = "FROM oauth_grants WHERE code_hash = $1"
	kByUser     = "WHERE user_id = $1 AND refresh_hash IS NOT NULL"
	kByID       = "used_at FROM oauth_grants WHERE id = $1"
	kClaim      = "UPDATE oauth_grants SET code_expires_at = NULL, refresh_hash"
	kRotate     = "SET refresh_prev_hash = refresh_hash, refresh_hash = $2"
	kGrace      = "SET refresh_prev_hash = NULL"
	kLive       = "SELECT id FROM oauth_grants WHERE id = $1 AND refresh_expires_at"
	kRevoke     = "DELETE FROM oauth_grants WHERE id = $1 AND user_id = $2"
	kRevokeAll  = "DELETE FROM oauth_grants WHERE user_id = $1 RETURNING"
	kDelGrant   = "=DELETE FROM oauth_grants WHERE id = $1"
	kByClient   = "DELETE FROM oauth_grants WHERE client_id"
	kToken      = "updated_at FROM oauth_tokens WHERE owner = $1 AND resource = $2"
	kConns      = "FROM oauth_tokens WHERE owner = $1 ORDER BY resource"
	kKeep       = "INSERT INTO oauth_tokens (owner, resource, issuer, client_id, scopes, access, refresh"
	kDisconnect = "=DELETE FROM oauth_tokens WHERE owner = $1 AND resource = $2"
	kLease      = "SET lease_until = $3"
	kWrite      = "UPDATE oauth_tokens SET scopes"
	kRegRead    = "=SELECT client_id, secret FROM oauth_registrations WHERE issuer = $1"
	kSecret     = "WHERE issuer = $1 AND client_id = $2"
	kMark       = "INSERT INTO oauth_registrations (issuer, client_id, created_at) VALUES ($1"
	kRegister   = "INSERT INTO oauth_registrations (issuer, client_id, secret"
)

// flaw is one way the code under test goes wrong, and the message a test of
// the suite then reports.
type flaw struct {
	name string
	// run puts the flaw in force for t, may change the recorder, and
	// returns the suite's code to run.
	run  func(t *testing.T, s *suite, r *recorder) func(t T)
	want string
}

// tests returns the suite's tests by name, as Run runs them.
func (s *suite) tests() map[string]func(t T) {
	all := s.connectorTests()
	maps.Copy(all, map[string]func(t T){
		"Table": s.testTable, "TableClash": s.testTableClash, "Flow": s.testFlow, "Codes": s.testCodes,
		"Refresh": s.testRefresh, "NoGrace": s.testNoGrace, "RevokeURL": s.testRevokeEndpoint, "Clients": s.testClients, "Grants": s.testGrants,
		"Register": s.testRegister, "Prune": s.testPrune, "DBError": s.testDBError, "Race": s.testRace, "Errors": s.testErrors,
		"RemoveDoc": s.testRemoveDocument, "Documents": s.testDocuments, "DocLimit": s.testDocumentLimit, "AppPolicy": s.testAppPolicy,
		"Delegated": s.testDelegated, "TokenRules": s.testTokenRules, "Registry": s.testRegistry, "Evicted": s.testEvicted,
	})

	return all
}

// test returns a run of the suite's test name with rs in force.
func test(name string, rs ...*rule) func(t *testing.T, s *suite, r *recorder) func(t T) {
	return func(t *testing.T, s *suite, _ *recorder) func(t T) {
		apply(t, rs...)

		return s.tests()[name]
	}
}

// sided returns a run of the suite's test name with the rules mk makes,
// from a side env, in force.
func sided(name string, mk func(t *testing.T, x *env) []*rule) func(t *testing.T, s *suite, r *recorder) func(t T) {
	return func(t *testing.T, s *suite, _ *recorder) func(t T) {
		apply(t, mk(t, s.side(t))...)

		return s.tests()[name]
	}
}

// revoked returns a run of the suite's test name in which a side env's
// grant is revoked ahead of the nth statement of key.
func revoked(name, key string, n int64) func(t *testing.T, s *suite, r *recorder) func(t T) {
	return sided(name, func(_ *testing.T, x *env) []*rule { return []*rule{revokeAt(x, key, n)} })
}

// helper returns a run of fn.
func helper(fn func(s *suite, t T)) func(t *testing.T, s *suite, r *recorder) func(t T) {
	return func(_ *testing.T, s *suite, _ *recorder) func(t T) { return func(t T) { fn(s, t) } }
}

// TestFlaws checks the suite reports each flaw.
func TestFlaws(t *testing.T) {
	s := newSuite(t, openFake)
	for _, f := range flaws() {
		t.Run(f.name, func(t *testing.T) {
			// Set the flaw, then run the code with a recorder.
			var tmpl recorder
			run := f.run(t, s, &tmpl)
			got := record(t, run, func(r *recorder) { r.tempDir = tmpl.tempDir })
			for _, m := range got {
				if strings.Contains(m, f.want) {
					return
				}
			}

			t.Errorf("got %q, want a message with %q", got, f.want)
		})
	}
}

// router returns a router whose route answers with status and body.
func router(t testing.TB, route string, status int, body string) *web.Router {
	r := testkit.Router(t)
	r.Handle(route, func(w http.ResponseWriter, _ *http.Request) error {
		w.WriteHeader(status)
		_, err := w.Write([]byte(body))

		return err
	})

	return r
}

// unwritable returns a TempDir whose folder cannot be made: its parent is
// a file.
func unwritable(t *testing.T) func() string {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	return func() string { return filepath.Join(file, "none") }
}

// flaws returns every flaw.
func flaws() []flaw {
	return slices.Concat(helperFlaws(), issuerFlaws(), connectorFlaws())
}

// connectorFlaws are the flaws the Connector's tests report.
func connectorFlaws() []flaw {
	return []flaw{
		// Helpers.
		{"PathOf", helper(func(_ *suite, t T) { pathOf(t, "%zz") }), "invalid URL escape"},
		{"Start", helper(func(_ *suite, t T) {
			e := &env{}
			e.user = webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Location", "http://[::1")
				w.WriteHeader(http.StatusFound)
			}))
			e.start(t, mcpURL, nil)
		}), "missing ']'"},
		{"Connect", helper(func(_ *suite, t T) {
			e := &env{finished: errFault}
			e.user = webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/connect/start":
					http.Redirect(w, r, "https://app.test/a", http.StatusFound)
				case r.Method == http.MethodPost:
					http.Redirect(w, r, "https://app.test/b", http.StatusSeeOther)
				default:
					e.consent = &oauth.Consent{}
				}
			}))
			e.connect(t, mcpURL, nil)
		}), "Finish = "},
		{"Expire", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			e := s.setup(t, nil)
			apply(t, failAt("UPDATE oauth_tokens SET expires_at = $1, updated_at = $2", 1))
			return func(t T) { e.expire(t) }
		}, "refused"},

		// Connect.
		{"Connect/Connection", test("Connect", alterAt(kCode, 1, set("scopes", `["apps:write"]`))), "connection "},
		{"Connect/Token", test("Connect", failAt(kToken, 1)), "Token = "},
		{"Connect/Seen", test("Connect", alterAt(kCode, 1, set("user_id", "u2"))), "seen "},
		{"Connect/Refresh", test("Connect", failAt(kWrite, 1)), "refresh = "},
		{"Connect/Again", test("Connect", failAt(kToken, 4)), "refreshed again"},
		{"Connect/Connections", test("Connect", failAt(kConns, 1)), "Connections = "},
		{"Connect/Disconnect", test("Connect", failAt(kDisconnect, 1)), "refused"},
		{"Connect/Grants", test("Connect", alterAt(kByUser, 1, addRow)), "grants "},
		{"Connect/Twice", test("Connect", append(replay(kToken, 5, 6), alterAt(kDisconnect, 2, count(1)))...), "Disconnect twice"},
		{"Connect/After", test("Connect", failAt(kToken, 7)), "Token after Disconnect"},
		{"Connect/Connected", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			x := s.sideConnector(t)
			apply(t, runAt(kDisconnect, 1, func(*store) { x.connect(t, mcpURL, nil) }))
			return s.testConnect
		}, "connected "},
		{"Connect/Disconnected", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			x := s.sideConnector(t)
			x.connect(t, mcpURL, nil)
			apply(t, runAt(kDisconnect, 1, func(*store) {
				if err := x.svc.Connector.Disconnect(context.Background(), "u1", mcpURL); err != nil {
					t.Error(err)
				}
			}))
			return s.testConnect
		}, "disconnected "},

		// Refreshes.
		{"Refreshes/Connect", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			refuseCalls(t, "as.fake", "/token")
			return s.testRefreshes
		}, "refused"},
		{"Refreshes/Refresh", test("Refreshes", failAt(kWrite, 1)), "refresh = "},
		{"Refreshes/Connections", test("Refreshes", alterAt(kConns, 1, empty)), "connections "},
		{"Refreshes/ServerError", test("Refreshes", alterAt(kToken, 3, empty)), "refresh on a server error"},
		{"Refreshes/NoMetadata", test("Refreshes", alterAt(kToken, 5, empty)), "refresh with no metadata"},
		{"Refreshes/Cut", test("Refreshes", alterAt(kToken, 7, empty)), "refresh cut"},
		{"Refreshes/InvalidClient", test("Refreshes", alterAt(kToken, 9, empty)), "refresh refused invalid_client"},
		{"Refreshes/Stays", test("Refreshes", alterAt(kConns, 2, empty)), "connections "},
		{"Refreshes/Refused", test("Refreshes", failAt(kToken, 11)), "refused refresh"},
		{"Refreshes/Gone", test("Refreshes", alterAt(kConns, 3, addRow)), "connections "},
		{"Refreshes/Audience", test("Refreshes", alterAt(kToken, 13, empty)), "refresh for another audience"},
		{"Refreshes/Only", test("Refreshes", failAt(kToken, 15)), "Token = "},
		{"Refreshes/End", test("Refreshes", failAt("=UPDATE oauth_tokens SET expires_at = $1", 1)), "refused"},
		{"Refreshes/Past", test("Refreshes", failAt(kToken, 16)), "Token past its end"},
		{"Refreshes/Disconnect", test("Refreshes", failAt(kDisconnect, 1)), "Disconnect = "},
		{"Refreshes/Gone2", test("Refreshes", failAt(kDisconnect, 2)), "Disconnect = "},

		// UserRefused.
		{"UserRefused/First", test("UserRefused", failAt("SET expires_at = $3", 1)), "first 401"},
		{"UserRefused/Second", test("UserRefused", alterAt(kToken, 2, set("scopes", `["x"]`))), "second 401"},
		{"UserRefused/Token", test("UserRefused", failAt(kToken, 3)), "Token after a 401"},
		{"UserRefused/New", test("UserRefused", failAt("SET expires_at = $3", 2)), "first 401 of the new token"},

		// FakeServer.
		{"FakeServer/Registered", calls("FakeServer", "as.fake", "/token", 0), "Finish = "},
		{"FakeServer/NoIss", calls("FakeServer", "as2.fake", "/token", 0), "Finish = "},
		{"FakeServer/Audience", calls("FakeServer", "as.fake", "/revoke", 0), "Finish = "},
		{"FakeServer/Answer", calls("FakeServer", "as.fake", "/token", 3), "Finish with 200"},
		{"FakeServer/Secret", calls("FakeServer", "as3.fake", "/token", 0), "Finish = "},
		{"FakeServer/RegisterFailed", test("FakeServer", alterAt(kRegRead, 9, addRow)), "Start with a failed registration"},
		{"FakeServer/OnlyPair", calls("FakeServer", "as.fake", "/register", 0), "Start = "},
		{"FakeServer/NoClient", test("FakeServer", alterAt(kRegRead, 17, addRow)), "Start with no client"},

		// Unconfirmed, Service, Coalesce, NoDocument.
		{"Unconfirmed/Metadata", calls("Unconfirmed", "app.test", "/.well-known/oauth-protected-resource/mcp", 0), "want IssuerUnconfirmed"},
		{"Unconfirmed/Confirmed", calls("Unconfirmed", "app.test", "/.well-known/oauth-authorization-server", 0), "Start = "},
		{"Service/Token", calls("Service", "as.fake", "/token", 0), "Token = "},
		{"Coalesce/Refresh", test("Coalesce", failAt(kWrite, 0)), "refreshes"},
		{"NoDocument/Start", test("NoDocument", alterAt(kRegRead, 1, addRow)), "Start = "},

		// Lease.
		{"Lease/Both", test("Lease", failAt(kWrite, 0)), "refreshes"},
		{"Lease/Held", test("Lease", failAt("=UPDATE oauth_tokens SET lease_until = $1", 1)), "refused"},
		{"Lease/Past", test("Lease", failAt(kWrite, 2)), "Token past a lease"},
		{"Lease/Renew", test("Lease", failAt("=UPDATE oauth_tokens SET lease_until = $1", 2)), "refused"},
		{"Lease/Renewed", test("Lease", failAt("=UPDATE oauth_tokens SET expires_at = $1", 1)), "refused"},
		{"Lease/Waited", test("Lease", failAfter(kToken, "=UPDATE oauth_tokens SET lease_until = $1", 2)...), "Token renewed by another"},
		{"Lease/Gone", test("Lease", failAt("=UPDATE oauth_tokens SET lease_until = $1", 3)), "refused"},
		{"Lease/Delete", test("Lease", failAt("=DELETE FROM oauth_tokens", 1)), "refused"},
		{"Lease/Consent", test("Lease", failAfter(kToken, "=UPDATE oauth_tokens SET lease_until = $1", 3)...), "Token of a connection gone"},

		// ConnDBError.
		{"ConnDBError/Nil", test("ConnDBError", alterAt(kToken, 3, fresh)), "lease = nil"},
		{"ConnDBError/Callback", calls("ConnDBError", "as.fake", "/token", 0), "refused"},
		{"ConnDBError/Drop", test("ConnDBError", alterAt(kToken, 7, empty)), "refused refresh with a failed drop"},
		{"ConnDBError/SecretRead", test("ConnDBError", alterAt(kToken, 9, empty)), "refresh with a failed secret read"},
		{"ConnDBError/Disconnect", test("ConnDBError", failAt(kDisconnect, 1)), "refused"},
		{"ConnDBError/Again", test("ConnDBError", failAt(kKeep, 3)), "refused"},
		{"ConnDBError/Lease", test("ConnDBError", failAt("=UPDATE oauth_tokens SET lease_until = $1", 1)), "refused"},
		{"ConnDBError/Waiting", test("ConnDBError", alterAt(kToken, 12, empty)), "waiting read"},
		{"ConnDBError/Unlease", test("ConnDBError", failAt("=UPDATE oauth_tokens SET lease_until = NULL", 1)), "refused"},
		{"ConnDBError/Under", test("ConnDBError", failAt(kToken, 13)), "row gone under the lease"},
		{"ConnDBError/Third", test("ConnDBError", failAt(kKeep, 4)), "refused"},
		{"ConnDBError/Meanwhile", test("ConnDBError", alterAt(kDisconnect, 2, count(1))), "Disconnect of a row gone meanwhile"},

		// Tabs, Backoff, OneRegister.
		{"Tabs/Two", calls("Tabs", "as.fake", "/token", 0), "Finish = "},
		{"Tabs/Second", calls("Tabs", "as.fake", "/token", 3), "Finish = "},
		{"Backoff/Connect", calls("Backoff", "as.fake", "/token", 0), "refused"},
		{"OneRegister/Other", test("OneRegister", alterAt(kRegRead, 2, empty)), "Location "},
		{"OneRegister/Delete", test("OneRegister", failAt("=DELETE FROM oauth_registrations", 1)), "refused"},
		{"OneRegister/Loop", test("OneRegister", failAt("=DELETE FROM oauth_registrations", 2)), "refused"},
		{"OneRegister/Found", test("OneRegister", alterAt(kRegRead, 4, addRow)), "Start with read 2 failing"},
		{"OneRegister/After", test("OneRegister", failAt("=DELETE FROM oauth_registrations", 4)), "refused"},
		{"OneRegister/Register", calls("OneRegister", "as.fake", "/register", 0), "Location "},

		// Disconnect.
		{"Disconnect/Connect", calls("Disconnect", "as.fake", "/token", 0), "refused"},
		{"Disconnect/Token", test("Disconnect", failAt(kToken, 1)), "Token = "},
		{"Disconnect/Connections", test("Disconnect", alterAt(kConns, 1, addRow)), "connections "},
		{"Disconnect/Revoked", calls("Disconnect", "as.fake", "/revoke", 0), "revoked "},
		{"Disconnect/Again", calls("Disconnect", "as.fake", "/token", 3), "refused"},
		{"Disconnect/Lease", test("Disconnect", alterAt(kToken, 4, empty)), "Token past its lease"},
		{"Disconnect/Unlease", test("Disconnect", failAt("=UPDATE oauth_tokens SET lease_until = NULL", 1)), "refused"},
		{"Disconnect/Renewed", test("Disconnect", failAt(kToken, 7)), "Token renewed meanwhile"},

		// MixUp, MixUp2, SecMixUp, ForgedMark.
		{"MixUp/Own", calls("MixUp", "evil.fake", "/token", 0), "Finish on its own callback"},
		{"MixUp2/NoClient", test("MixUp2", alterAt(kRegRead, 1, addRow)), "Start = "},
		{"MixUp2/Document", test("MixUp2", alterAt(kRegRead, 2, addRow)), "Location "},
		{"MixUp2/Mark", test("MixUp2", alterAt(kRegRead, 3, addRow)), "Start with the mark write failing"},
		{"MixUp2/Downgrade", test("MixUp2", alterAt(kRegRead, 4, empty)), "Start after a downgrade"},
		{"SecMixUp/NoClient", test("SecMixUp", alterAt(kRegRead, 1, addRow)), "Start "},
		{"ForgedMark/Row", test("ForgedMark", failAt("VALUES ('https://other.test'", 1)), "refused"},

		// Bounds.
		{"Bounds/Connect", calls("Bounds", "as.fake", "/token", 0), "refused"},
		{"Bounds/Token", test("Bounds", failAt(kToken, 1)), "Token = "},
		{"Bounds/End", test("Bounds", failAt("=UPDATE oauth_tokens SET expires_at = $1", 1)), "refused"},
		{"Bounds/Refresh", test("Bounds", failAt(kWrite, 1)), "Token at its end"},
		{"Bounds/Long", calls("Bounds", "as.fake", "/token", 3), "refused"},
		{"Bounds/Fill", test("Bounds", failAt("i < 99", 1)), "refused"},
		{"Bounds/Renew", test("Bounds", alterAt("SELECT COUNT(*) FROM oauth_tokens", 3, set("count", int64(100)))), "Finish renewing one"},
		{"Bounds/Hundredth", test("Bounds", failAt("'https://x.test/100'", 1)), "refused"},
		{"Bounds/Delete", test("Bounds", failAt("WHERE resource = 'https://api.fake/r'", 1)), "refused"},
		{"Bounds/Past", test("Bounds", alterAt("SELECT COUNT(*) FROM oauth_tokens", 4, set("count", int64(0)))), "Finish past 100 connections"},
	}
}

// calls returns a run of the suite's test name in which the app's client
// refuses the nth call to host and path, or every one when n is 0.
func calls(name, host, path string, n int64) func(t *testing.T, s *suite, r *recorder) func(t T) {
	return func(t *testing.T, s *suite, _ *recorder) func(t T) {
		refuseCallAt(t, host, path, n)

		return s.tests()[name]
	}
}

// helperFlaws are the flaws the suite's helpers report.
func helperFlaws() []flaw {
	missing := func(t *testing.T, r *recorder) { r.tempDir = unwritable(t) }

	return []flaw{
		{"NewSuite", func(t *testing.T, s *suite, r *recorder) func(t T) {
			missing(t, r)
			return func(t T) { newSuite(t, s.open) }
		}, "app.log"},
		{"Open", helper(func(s *suite, t T) { s.setupOn(t, s.migrated(t), map[string]any{"OAuthIssuerKeys": []config.Secret{}}) }), "oauth"},
		{"Migrated", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			apply(t, failAt(kLedger, 1))
			return func(t T) { s.migrated(t) }
		}, "refused"},
		{"OpenDB", helper(func(s *suite, t T) { s.openDB(t, "nope://x") }), "nope"},
		{"Client", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			e := s.setup(t, nil)
			apply(t, failAt(kAddClient, 1))
			return func(t T) { e.client(t, "cli", false) }
		}, "refused"},
		{"Code", helper(func(_ *suite, t T) {
			e := &env{}
			e.user = webtest.New(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					e.consent = &oauth.Consent{}
					return
				}

				http.Redirect(w, r, appCB+"?state=x", http.StatusSeeOther)
			}))
			e.code(t, "cli", "apps:read")
		}), "Location "},
		{"Token", helper(func(_ *suite, t T) {
			e := &env{router: router(t, "POST /oauth/token", http.StatusOK, "x")}
			e.token(t, nil, "", "")
		}), "token answer"},
		{"Redeem", helper(func(_ *suite, t T) {
			e := &env{router: router(t, "POST /oauth/token", http.StatusOK, "{}")}
			e.redeem(t, "cli", "c")
		}), "redeem = "},
		{"WantError", helper(func(_ *suite, t T) { wantError(t, "x", 200, tokens{}, 400, "invalid_grant") }), "x = 200"},
		{"GrantOf", helper(func(s *suite, t T) { s.setup(t, nil).grantOf(t) }), "grants "},
	}
}

// issuerFlaws are the flaws the Issuer's tests report.
func issuerFlaws() []flaw {
	return []flaw{
		// Table.
		{"Table/Files", func(t *testing.T, _ *suite, _ *recorder) func(t T) {
			return (&suite{open: openFake, dir: t.TempDir()}).testTable
		}, "files "},
		{"Table/Second", func(t *testing.T, s *suite, r *recorder) func(t T) {
			r.tempDir = unwritable(t)

			return s.testTable
		}, "second issuer-table = "},
		{"Table/Wrote", func(t *testing.T, _ *suite, r *recorder) func(t T) {
			own := newSuite(t, openFake)
			r.tempDir = func() string { return own.dir }

			return own.testTable
		}, "second issuer-table wrote"},
		{"Table/NoFolder", func(t *testing.T, _ *suite, r *recorder) func(t T) {
			own, calls, real := newSuite(t, openFake), 0, t.TempDir()
			r.tempDir = func() string {
				if calls++; calls == 3 {
					if err := os.Mkdir(filepath.Join(own.dir, "none"), 0o755); err != nil {
						t.Error(err)
					}
				}

				return real
			}

			return own.testTable
		}, "issuer-table into no folder"},

		// TableClash.
		{"TableClash/Create", test("TableClash", failAt("CREATE TABLE oauth_clients (id INTEGER", 1)), "refused"},
		{"TableClash/Refuse", test("TableClash", failAt("=SELECT 1 FROM oauth_clients WHERE 1 = 0", 1)), "issuer-table on the app's table"},
		{"TableClash/Wrote", func(t *testing.T, s *suite, r *recorder) func(t T) {
			dir := t.TempDir()
			r.tempDir = func() string { return dir }

			return s.testTableClash
		}, "issuer-table wrote"},
		{"TableClash/Migrate", test("TableClash", failAt(kLedger, 1)), "refused"},
		{"TableClash/Own", test("TableClash", failAt(kClientCols, 0)), "issuer-table = "},

		// Flow.
		{"Flow/Consent", test("Flow", alterAt(kClient, 1, set("name", "X"))), "consent "},
		{"Flow/Tokens", test("Flow", alterAt(kCode, 1, set("scopes", `["apps:write"]`))), "tokens "},
		{"Flow/Seen", test("Flow", alterAt(kByUser, 1, set("id", "X"))), "seen "},
		{"Flow/Grant", test("Flow", alterAt(kByUser, 1, set("client_name", "X"))), "grant "},
		{"Flow/Live", test("Flow", failAt(kLive, 1)), "Live = "},
		{"Flow/RevokeOther", test("Flow", alterAt(kRevoke, 1, count(1))), "Revoke of another user's grant"},
		{"Flow/Revoke", test("Flow", failAt(kRevoke, 2)), "refused"},
		{"Flow/LiveAfter", test("Flow", alterAt(kLive, 2, addRow)), "Live after Revoke"},
		{"Flow/Created", sided("Flow", func(t *testing.T, x *env) []*rule {
			return []*rule{runAt(kRevoke, 1, func(*store) { x.code(t, "cli", "apps:read") })}
		}), "created "},
		{"Flow/Revoked", revoked("Flow", kRevoke, 1), "revoked "},

		// Codes.
		{"Codes/Redeem", test("Codes", failAt(kCode, 6)), "redeem = "},
		{"Codes/Reuse", test("Codes", alterAt(kByUser, 2, addRow)), "grants after reuse"},
		{"Codes/Expire", test("Codes", failAt("UPDATE oauth_grants SET code_expires_at = $1", 1)), "refused"},
		{"Codes/Revoked", revoked("Codes", "UPDATE oauth_grants SET code_expires_at = $1", 1), "revoked "},

		// Refresh.
		{"Refresh/Rotate", test("Refresh", failAt(kRotate, 1)), "refresh = "},
		{"Refresh/Grace", test("Refresh", failAt(kGrace, 1)), "refresh in the grace"},
		{"Refresh/Again", test("Refresh", failAt(kRotate, 2)), "refresh = "},
		{"Refresh/Replaced", test("Refresh", failAt("UPDATE oauth_grants SET refresh_replaced_at = $1", 1)), "refused"},
		{"Refresh/Expire", test("Refresh", failAt("UPDATE oauth_grants SET refresh_expires_at = $1", 1)), "refused"},
		{"Refresh/Revoked", revoked("Refresh", "UPDATE oauth_grants SET refresh_expires_at = $1", 1), "revoked "},

		// NoGrace.
		{"NoGrace/Rotate", test("NoGrace", failAt(kRotate, 1)), "refresh = "},
		{"NoGrace/Grants", test("NoGrace", alterAt(kByUser, 1, addRow)), "grants "},

		// RevokeURL.
		{"RevokeURL/Redeem", test("RevokeURL", failAt(kCode, 1)), "redeem = "},
		{"RevokeURL/Refresh", test("RevokeURL", failAt(kRotate, 1)), "refresh = "},
		{"RevokeURL/NewGrant", test("RevokeURL", failAt(kCode, 2)), "redeem = "},
		{"RevokeURL/Grants", test("RevokeURL", alterAt(kByUser, 2, addRow)), "grants "},
		{"RevokeURL/Revoked", revoked("RevokeURL", kRotate, 1), "revoked "},

		// Clients.
		{"Clients/Add", test("Clients", failAt(kAddClient, 1)), "AddClient = "},
		{"Clients/Again", test("Clients", skipAt(kAddClient, 2)), "AddClient again"},
		{"Clients/Consent", test("Clients", alterAt(kClient, 1, set("secret_hash", nil))), "consent "},
		{"Clients/Remove", test("Clients", failAt(kByClient, 1)), "refused"},
		{"Clients/Twice", test("Clients", alterAt(kDelClient, 2, count(1))), "RemoveClient twice"},
		{"Clients/Revoked", test("Clients", alterAt(kByUser, 1, addRow)), "revoked "},

		// Grants.
		{"Grants/List", test("Grants", alterAt(kByUser, 1, first)), "Grants = "},
		{"Grants/RevokeAll", test("Grants", failAt(kRevokeAll, 1)), "refused"},
		{"Grants/After", test("Grants", alterAt(kByUser, 2, addRow)), "Grants after RevokeAll"},
		{"Grants/Revoked", test("Grants", alterAt(kRevokeAll, 1, first)), "revoked "},

		// Register and Prune.
		{"Register/Redeem", test("Register", failAt(kCode, 2)), "redeem = "},
		{"Prune/Insert", test("Prune", failAt("INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_expires_at", 1)), "refused"},
		{"Prune/Left", test("Prune", alterAt("SELECT id FROM oauth_grants WHERE user_id = 'u9'", 1, empty)), "left "},

		// DBError: a statement that fails another way, or finds nothing.
		{"DBError/Endpoint", test("DBError", alterAt(kCode, 1, empty)), "redeem claim = 400"},
		{"DBError/Redeem", test("DBError", failAt(kCode, 2)), "redeem = "},
		{"DBError/Write", test("DBError", alterAt(kByID, 1, empty)), "refresh rotate = 400"},
		{"DBError/Method", test("DBError", failAt(kByClient, 1)), "RemoveClient client = "},

		// Race.
		{"Race/Grants", test("Race", alterAt("=SELECT id FROM oauth_grants", 1, twice)), "grants "},
		{"Race/Lost", test("Race", failAt(kGrace, 1)), "the refresh that lost"},
		{"Race/Revoked", revoked("Race", kGrace, 1), "revoked "},

		// Errors.
		{"Errors/Add", test("Errors", failAt(kAddClient, 1)), "refused"},
		{"Errors/Origins", test("Errors", alterAt("SELECT origin FROM oauth_clients ORDER BY origin", 1, first)), "origins "},
		{"Errors/Page", test("Errors", alterAt(kClient, 2, set("redirect_uris", `["https://other.test/cb"]`))), "answer "},

		// RemoveDoc.
		{"RemoveDoc/Remove", test("RemoveDoc", failAt(kByClient, 1)), "RemoveClient = "},
		{"RemoveDoc/Grants", test("RemoveDoc", alterAt(kByUser, 2, addRow)), "grants "},
		{"RemoveDoc/Again", test("RemoveDoc", failAt(kByClient, 2)), "RemoveClient again"},
		{"RemoveDoc/Add", test("RemoveDoc", failAt(kAddClient, 1)), "refused"},
		{"RemoveDoc/Consent", test("RemoveDoc", alterAt(kClient, 7, set("name", "X"))), "consent "},
		{"RemoveDoc/Revoked", revoked("RemoveDoc", kAddClient, 1), "revoked "},
		{"RemoveDoc/Refused", refusedAt("RemoveDoc", kAddClient, 1), "refused "},

		// Documents.
		{"Documents/Kept", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			refuseCache(t)
			return s.testDocuments
		}, "2 fetches"},
		{"Documents/Moved", func(t *testing.T, s *suite, _ *recorder) func(t T) {
			refuseCalls(t, "client.test", "/moved.json")
			return s.testDocuments
		}, "fetches of the moved document"},
		{"Documents/Refused", refusedAt("Documents", kClient, 1), "refused "},

		// Delegated, TokenRules, Registry, Evicted.
		{"Delegated/Grants", test("Delegated", alterAt(kByUser, 1, addRow)), "grants "},
		{"TokenRules/Insert", test("TokenRules", failAt("INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_hash", 1)), "refused"},
		{"TokenRules/Revoked", revoked("TokenRules", "INSERT INTO oauth_grants (id, user_id, client_id, resource, scopes, code_hash", 1), "revoked "},
		{"Registry/Fill", test("Registry", failAt("INSERT INTO oauth_clients (id, name, redirect_uris, origin, created_at) WITH", 1)), "refused"},
		{"Registry/Age", test("Registry", failAt("UPDATE oauth_clients SET created_at = $1 WHERE id = 'r7'", 1)), "refused"},
		{"Registry/Evicted", test("Registry", alterAt("SELECT id FROM oauth_clients WHERE id = 'r7'", 1, addRow)), "r7 left"},
		{"Registry/Old", test("Registry", failAt("UPDATE oauth_clients SET created_at = $1 WHERE id IN", 1)), "refused"},
		{"Registry/Grant", test("Registry", failAt("AND id <> 'r2'", 1)), "refused"},
		{"Registry/Pruned", test("Registry", alterAt("SELECT id FROM oauth_clients WHERE id IN", 1, empty)), "left "},
		{"Registry/Every", test("Registry", failAt("SELECT 'g-' || id, 'u1', id, $1, '[]', $2 FROM oauth_clients WHERE origin = 'register' AND NOT EXISTS", 1)), "refused"},
		{"Evicted/Delete", test("Evicted", failAt(kDelClient, 1)), "refused"},
		{"Evicted/Grants", test("Evicted", alterAt("=SELECT id FROM oauth_grants", 1, addRow)), "grants "},
	}
}

// refusedAt returns a run of the suite's test name in which a side env
// refuses a document client ahead of the nth statement of key, which tells
// ClientRefused once more.
func refusedAt(name, key string, n int64) func(t *testing.T, s *suite, r *recorder) func(t T) {
	return sided(name, func(_ *testing.T, x *env) []*rule {
		return []*rule{runAt(key, n, func(*store) { x.user.Get(authPath("https://client.test/none.json", nil)) })}
	})
}

// refuseCache makes every cache write fail until t ends.
func refuseCache(t testing.TB) {
	t.Helper()
	testkit.Events(t, event.Before(func(context.Context, cache.Write) error { return errFault }))
}
