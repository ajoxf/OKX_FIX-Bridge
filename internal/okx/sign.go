// Package okx contains the OKX v5 protocol pieces the bridge needs:
// request signing, endpoints, instrument rules and size/price conversion,
// client order IDs, order-type mapping and cancel reasons.
//
// Order entry is WebSocket-first (private WS "order" ops); REST is used for
// instruments, balances, reconciliation, Cancel All After and as a fallback
// for cancels and lookups only.
package okx

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"strconv"
	"time"
)

// Sign returns Base64(HMAC-SHA256(prehash, secret)) as OKX requires.
func Sign(secret, prehash string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(prehash))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// RESTTimestamp formats t as OKX's REST timestamp: ISO 8601 UTC with
// millisecond precision, e.g. 2020-12-08T09:08:57.715Z.
func RESTTimestamp(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.000Z")
}

// SignREST signs a REST request. path includes the query string for GET
// requests; body is the exact JSON string sent (empty for GET).
func SignREST(secret string, ts time.Time, method, path, body string) (timestamp, signature string) {
	timestamp = RESTTimestamp(ts)
	return timestamp, Sign(secret, timestamp+method+path+body)
}

// LoginArgs is one entry of a WS login request.
type LoginArgs struct {
	APIKey     string `json:"apiKey"`
	Passphrase string `json:"passphrase"`
	Timestamp  string `json:"timestamp"`
	Sign       string `json:"sign"`
}

// WSLogin builds the private WebSocket login arguments. The timestamp is
// Unix seconds; the prehash is timestamp + "GET" + "/users/self/verify".
// OKX expires the request 30 s after the timestamp, so clocks must be synced.
func WSLogin(apiKey, secret, passphrase string, ts time.Time) LoginArgs {
	s := strconv.FormatInt(ts.Unix(), 10)
	return LoginArgs{
		APIKey:     apiKey,
		Passphrase: passphrase,
		Timestamp:  s,
		Sign:       Sign(secret, s+"GET"+"/users/self/verify"),
	}
}
