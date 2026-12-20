module github.com/go-behemoth/behemoth/service

go 1.26.0

replace (
	github.com/go-behemoth/behemoth => ../
	github.com/go-behemoth/behemoth/storage/adapters/mysql => ../storage/adapters/mysql
	github.com/go-behemoth/behemoth/storage/adapters/postgres => ../storage/adapters/postgres
)

require (
	github.com/go-behemoth/behemoth v0.2.0
	github.com/go-behemoth/behemoth/storage/adapters/mysql v0.0.0
	github.com/go-behemoth/behemoth/storage/adapters/postgres v0.0.0
	github.com/jackc/pgx/v5 v5.13.0
	github.com/stretchr/testify v1.12.1
	go.yaml.in/yaml/v3 v3.0.5
)

require (
	filippo.io/edwards25519 v1.2.0 // indirect
	github.com/go-sql-driver/mysql v1.10.1 // indirect
	github.com/golang-jwt/jwt/v5 v5.3.1 // indirect
	github.com/google/uuid v1.6.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/puddle/v2 v2.2.3 // indirect
	golang.org/x/crypto v0.58.0 // indirect
	golang.org/x/sync v0.24.0 // indirect
	golang.org/x/sys v0.49.0 // indirect
	golang.org/x/text v0.43.0 // indirect
)
