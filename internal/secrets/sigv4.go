package secrets

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"sort"
	"strings"
	"time"
)

// awsCreds is one set of AWS credentials. Never log it.
type awsCreds struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	Expires         time.Time // zero = does not expire (env credentials)
}

func (c awsCreds) String() string   { return "awsCreds{redacted}" }
func (c awsCreds) GoString() string { return c.String() }

// signV4 signs req with AWS Signature Version 4. It signs the Host,
// Content-Type and every X-Amz-* header present, plus the body hash. The
// request must carry its body in body (req.Body is not read).
func signV4(req *http.Request, body []byte, cr awsCreds, region, service string, now time.Time) {
	now = now.UTC()
	amzDate := now.Format("20060102T150405Z")
	day := now.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	if cr.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", cr.SessionToken)
	}
	host := req.Host
	if host == "" {
		host = req.URL.Host
	}

	hdrs := map[string]string{"host": host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			hdrs[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	names := make([]string, 0, len(hdrs))
	for k := range hdrs {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHdrs strings.Builder
	for _, k := range names {
		canonHdrs.WriteString(k)
		canonHdrs.WriteByte(':')
		canonHdrs.WriteString(hdrs[k])
		canonHdrs.WriteByte('\n')
	}
	signed := strings.Join(names, ";")

	path := req.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	bodyHash := sha256.Sum256(body)
	canon := strings.Join([]string{
		req.Method,
		path,
		req.URL.RawQuery, // our requests carry no query; AWS wants it sorted
		canonHdrs.String(),
		signed,
		hex.EncodeToString(bodyHash[:]),
	}, "\n")
	canonHash := sha256.Sum256([]byte(canon))
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(canonHash[:])

	k := hmacSHA256([]byte("AWS4"+cr.SecretAccessKey), day)
	k = hmacSHA256(k, region)
	k = hmacSHA256(k, service)
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, toSign))

	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+cr.AccessKeyID+"/"+scope+
		", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA256(key []byte, data string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(data))
	return m.Sum(nil)
}
