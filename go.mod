module github.com/ajoxf/OKX_FIX-Bridge

go 1.24

// golang.org/x modules are pinned to their official GitHub mirrors (same code,
// same versions quickfixgo requires) so the module builds in environments that
// can reach github.com but not golang.org. Safe to keep; remove if preferred.

replace golang.org/x/net => github.com/golang/net v0.24.0

replace golang.org/x/sys => github.com/golang/sys v0.19.0

replace golang.org/x/text => github.com/golang/text v0.14.0

replace golang.org/x/crypto => github.com/golang/crypto v0.22.0

replace golang.org/x/term => github.com/golang/term v0.19.0

require (
	github.com/prometheus/client_golang v1.20.5
	github.com/quickfixgo/quickfix v0.9.13
	github.com/shopspring/decimal v1.4.0
	golang.org/x/time v0.7.0
)

require (
	github.com/beorn7/perks v1.0.1 // indirect
	github.com/cespare/xxhash/v2 v2.3.0 // indirect
	github.com/jackc/pgpassfile v1.0.0 // indirect
	github.com/jackc/pgservicefile v0.0.0-20240606120523-5a60cdf6a761 // indirect
	github.com/jackc/pgx/v5 v5.7.1 // indirect
	github.com/jackc/puddle/v2 v2.2.2 // indirect
	github.com/klauspost/compress v1.17.11 // indirect
	github.com/minio/highwayhash v1.0.3 // indirect
	github.com/munnerz/goautoneg v0.0.0-20191010083416-a7dc8b61c822 // indirect
	github.com/nats-io/jwt/v2 v2.5.8 // indirect
	github.com/nats-io/nats-server/v2 v2.10.22 // indirect
	github.com/nats-io/nats.go v1.37.0 // indirect
	github.com/nats-io/nkeys v0.4.7 // indirect
	github.com/nats-io/nuid v1.0.1 // indirect
	github.com/prometheus/client_model v0.6.1 // indirect
	github.com/prometheus/common v0.55.0 // indirect
	github.com/prometheus/procfs v0.15.1 // indirect
	go.uber.org/automaxprocs v1.6.0 // indirect
	golang.org/x/crypto v0.28.0 // indirect
	golang.org/x/sync v0.8.0 // indirect
	golang.org/x/sys v0.26.0 // indirect
	golang.org/x/text v0.18.0 // indirect
	google.golang.org/protobuf v1.34.2 // indirect
)

require (
	github.com/gorilla/websocket v1.5.3
	github.com/pires/go-proxyproto v0.7.0 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/quagmt/udecimal v1.8.0 // indirect
	golang.org/x/net v0.26.0 // indirect
)

replace golang.org/x/sync => github.com/golang/sync v0.1.0

replace golang.org/x/time => github.com/golang/time v0.5.0

replace google.golang.org/protobuf => github.com/protocolbuffers/protobuf-go v1.34.2

replace go.uber.org/automaxprocs => github.com/uber-go/automaxprocs v1.6.0

replace gopkg.in/yaml.v3 => github.com/go-yaml/yaml v0.0.0-20220527083530-f6f7691b1fde

replace gopkg.in/check.v1 => github.com/go-check/check v0.0.0-20201130134442-10cb98267c6c

replace github.com/quickfixgo/quickfix => ./third_party/quickfix
