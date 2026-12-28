module go.vel.build/velocity/db/postgres

go 1.27

require (
	github.com/jackc/pgx/v5 v5.14.0
	go.vel.build/velocity v0.96.3-0.20261228184542-36b8046423e6
)

require (
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.4 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)

replace go.vel.build/velocity => ../..
