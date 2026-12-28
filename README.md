# velocity

Velocity is a Go web framework. `velocity.New` starts the core services
(logging, routing, cache, file storage, sessions, rate limits, an HTTP client)
from the app's config struct, and `App.Run` serves or runs a command.

```
go get go.vel.build/velocity@main
```

The module needs Go 1.27 or later.

## Drivers

The core links no driver. An app picks each one with a blank import, usually
in its `drivers.go`. Most drivers are packages inside this module, such as
`cache/memory`, `cache/redis`, `session/cookie`, `session/file`,
`storage/local`, `storage/memory` and `ratelimit/memory`.

Three drivers pull in third-party modules, so each is a module of its own and
needs its own `go get`, at `@main` too:

| Module | What it is |
|---|---|
| `go.vel.build/velocity/db/postgres` | Postgres for `db` |
| `go.vel.build/velocity/db/sqlite` | SQLite for `db` |
| `go.vel.build/velocity/storage/s3` | S3 for `storage` |

## Docs

- `go doc` on any package: every exported name has a doc comment.
- `example_test.go` in the root and in most packages: runnable examples.

## Tests

```
go test -race ./...
(cd db/postgres && go test -race ./...)
(cd db/sqlite && go test -race ./...)
(cd storage/s3 && go test -race ./...)
```
