module github.com/go-behemoth/behemoth/examples/quickstart

go 1.26.0

require (
	github.com/go-behemoth/behemoth v0.2.0
	github.com/go-behemoth/behemoth/storage/adapters/postgres v0.2.0
	github.com/lib/pq v1.12.3
)

require (
	github.com/golang-jwt/jwt/v5 v5.4.0 // indirect
	github.com/google/uuid v1.6.0 // indirect
	go.yaml.in/yaml/v3 v3.0.6 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace (
	github.com/go-behemoth/behemoth => ../../
	github.com/go-behemoth/behemoth/storage/adapters/postgres => ../../storage/adapters/postgres
)
