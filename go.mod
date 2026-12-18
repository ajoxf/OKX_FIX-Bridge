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
	github.com/quickfixgo/quickfix v0.9.13
	github.com/shopspring/decimal v1.4.0
)

require (
	github.com/gorilla/websocket v1.5.3
	github.com/pires/go-proxyproto v0.7.0 // indirect
	github.com/pkg/errors v0.9.1 // indirect
	github.com/quagmt/udecimal v1.8.0 // indirect
	golang.org/x/net v0.24.0 // indirect
)

replace golang.org/x/sync => github.com/golang/sync v0.1.0
