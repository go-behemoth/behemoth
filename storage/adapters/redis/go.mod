module github.com/go-behemoth/behemoth/storage/adapters/redis

go 1.26.0

require (
	github.com/go-behemoth/behemoth v0.2.0
	github.com/redis/go-redis/v9 v9.24.1
)

require (
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/golang-jwt/jwt/v5 v5.4.0 // indirect
	go.uber.org/atomic v1.12.0 // indirect
	golang.org/x/crypto v0.62.0 // indirect
	golang.org/x/sync v0.25.0 // indirect
	golang.org/x/sys v0.51.0 // indirect
)

replace github.com/go-behemoth/behemoth => ../../../
