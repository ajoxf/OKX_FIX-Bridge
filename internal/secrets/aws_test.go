package secrets

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Expected values were produced by botocore 1.45.7 (SigV4Auth) for the same
// request, credentials and time.
func TestSigV4MatchesBotocore(t *testing.T) {
	at := time.Date(2026, 12, 23, 14, 9, 25, 0, time.UTC)
	body := []byte(`{"SecretId":"nexus/prod/okx/sub-01"}`)
	cases := []struct {
		token, want string
	}{
		{"", "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261223/ap-south-1/secretsmanager/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-target, Signature=67f289e5271ee2167d4b023d25cfb99fa6375c89b034407d9c7cdc4ebb50c185"},
		{"FQoGZXIvYXdzEXAMPLETOKEN", "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20261223/ap-south-1/secretsmanager/aws4_request, SignedHeaders=content-type;host;x-amz-date;x-amz-security-token;x-amz-target, Signature=b79350f32d9ed4eb6b8debf999241c709b8626b669e172178ef41a8b0e012b76"},
	}
	for _, c := range cases {
		req, _ := http.NewRequest(http.MethodPost, "https://secretsmanager.ap-south-1.amazonaws.com/", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/x-amz-json-1.1")
		req.Header.Set("X-Amz-Target", "secretsmanager.GetSecretValue")
		cr := awsCreds{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", SessionToken: c.token}
		signV4(req, body, cr, "ap-south-1", "secretsmanager", at)
		if got := req.Header.Get("Authorization"); got != c.want {
			t.Errorf("token %q:\n got %s\nwant %s", c.token, got, c.want)
		}
		if got := req.Header.Get("X-Amz-Date"); got != "20261223T140925Z" {
			t.Errorf("X-Amz-Date %s", got)
		}
	}
}

// fakeAWS is a Secrets Manager plus an IMDSv2 endpoint.
type fakeAWS struct {
	mu        sync.Mutex
	secrets   map[string]string
	fail      map[string][]int // name -> statuses to return first (503, 400 throttling)
	calls     atomic.Int64
	imdsCalls atomic.Int64
	keyGen    atomic.Int64
	expiry    func() time.Time
	lastAuth  string
	lastToken string
	writes    []string
}

func (f *fakeAWS) secretsHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.calls.Add(1)
		target := r.Header.Get("X-Amz-Target")
		if r.Method != http.MethodPost || !writeTargets[target] && target != "secretsmanager.GetSecretValue" ||
			r.Header.Get("Content-Type") != "application/x-amz-json-1.1" {
			t.Errorf("bad request %s %v", r.Method, r.Header)
		}
		f.mu.Lock()
		f.lastAuth = r.Header.Get("Authorization")
		f.lastToken = r.Header.Get("X-Amz-Security-Token")
		f.mu.Unlock()
		if !strings.HasPrefix(f.lastAuth, "AWS4-HMAC-SHA256 Credential=") || !strings.Contains(f.lastAuth, "/ap-south-1/secretsmanager/aws4_request") {
			t.Errorf("bad auth %s", f.lastAuth)
		}
		b, _ := io.ReadAll(r.Body)
		var in struct{ SecretId, Name, SecretString, ClientRequestToken string }
		_ = json.Unmarshal(b, &in)
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		if writeTargets[target] && !uuidRe.MatchString(in.ClientRequestToken) {
			// As AWS: writes without the SDK must carry a token.
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"InvalidRequestException","Message":"You must provide a ClientRequestToken value."}`)
			return
		}
		if writeTargets[target] {
			f.write(w, target, in.SecretId, in.Name, in.SecretString)
			return
		}
		f.mu.Lock()
		if q := f.fail[in.SecretId]; len(q) > 0 {
			st := q[0]
			f.fail[in.SecretId] = q[1:]
			f.mu.Unlock()
			w.WriteHeader(st)
			if st == 400 {
				fmt.Fprint(w, `{"__type":"ThrottlingException","message":"Rate exceeded"}`)
			}
			return
		}
		v, ok := f.secrets[in.SecretId]
		f.mu.Unlock()
		switch {
		case in.SecretId == "nexus/prod/denied":
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"AccessDeniedException","Message":"not authorized"}`)
		case in.SecretId == "nexus/prod/binary":
			fmt.Fprint(w, `{"Name":"binary","SecretBinary":"AAEC"}`)
		case !ok:
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"com.amazonaws.secretsmanager#ResourceNotFoundException","message":"Secrets Manager can't find the specified secret."}`)
		default:
			_ = json.NewEncoder(w).Encode(map[string]string{"Name": in.SecretId, "SecretString": v})
		}
	}
}

func (f *fakeAWS) imdsHandler(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.imdsCalls.Add(1)
		switch {
		case r.Method == http.MethodPut && r.URL.Path == "/latest/api/token":
			if r.Header.Get("X-aws-ec2-metadata-token-ttl-seconds") == "" {
				w.WriteHeader(400)
				return
			}
			fmt.Fprint(w, "imds-token")
		case r.Header.Get("X-aws-ec2-metadata-token") != "imds-token":
			w.WriteHeader(401)
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/":
			fmt.Fprint(w, "nexus-bridge-role\n")
		case r.URL.Path == "/latest/meta-data/iam/security-credentials/nexus-bridge-role":
			n := f.keyGen.Add(1)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"Code": "Success", "AccessKeyId": fmt.Sprintf("ASIAROLE%d", n), "SecretAccessKey": "rolesecret",
				"Token": fmt.Sprintf("roletoken%d", n), "Expiration": f.expiry().Format(time.RFC3339),
			})
		default:
			w.WriteHeader(404)
		}
	}
}

func newFake(t *testing.T, env map[string]string, now func() time.Time) (*fakeAWS, *AWSStore) {
	t.Helper()
	f := &fakeAWS{
		secrets: map[string]string{
			"nexus/prod/fix/fxcubic-t": "s3cret-fix",
			"nexus/prod/fix/json":      `{"value":"from-json"}`,
			"nexus/prod/okx/sub-01":    `{"api_key":"k1","secret_key":"s1","passphrase":"p1"}`,
			"nexus/prod/okx/partial":   `{"api_key":"k1","secret_key":"TOPSECRET"}`,
			"nexus/prod/okx/notjson":   `TOPSECRET-not-json`,
		},
		fail:   map[string][]int{},
		expiry: func() time.Time { return now().Add(time.Hour) },
	}
	sm := httptest.NewServer(f.secretsHandler(t))
	im := httptest.NewServer(f.imdsHandler(t))
	t.Cleanup(sm.Close)
	t.Cleanup(im.Close)
	st, err := NewAWSStore(AWSConfig{
		Region: "ap-south-1", Prefix: "nexus/prod/", Endpoint: sm.URL,
		IMDSEndpoint: im.URL,
		Lookup:       func(k string) (string, bool) { v, ok := env[k]; return v, ok },
		Now:          now,
	})
	if err != nil {
		t.Fatal(err)
	}
	return f, st
}

func TestAWSStoreValues(t *testing.T) {
	now := func() time.Time { return time.Now() }
	f, st := newFake(t, nil, now)

	if v, err := st.Secret("fix/fxcubic-t"); err != nil || v != "s3cret-fix" {
		t.Fatalf("plain: %q %v", v, err)
	}
	if v, err := st.Secret("fix/json"); err != nil || v != "from-json" {
		t.Fatalf("json value: %q %v", v, err)
	}
	cr, err := st.OKX("okx/sub-01")
	if err != nil || cr.APIKey != "k1" || cr.SecretKey != "s1" || cr.Passphrase != "p1" {
		t.Fatalf("okx: %v %v", cr, err)
	}
	// Instance role credentials were used.
	if !strings.Contains(f.lastAuth, "Credential=ASIAROLE1/") || f.lastToken != "roletoken1" {
		t.Fatalf("role creds not used: %s / %s", f.lastAuth, f.lastToken)
	}
	// Cached: no new call.
	before := f.calls.Load()
	if _, err := st.Secret("fix/fxcubic-t"); err != nil {
		t.Fatal(err)
	}
	if f.calls.Load() != before {
		t.Fatal("value not cached")
	}
}

func TestAWSStoreErrorsNeverShowSecrets(t *testing.T) {
	_, st := newFake(t, nil, time.Now)
	for _, c := range []struct {
		ref      string
		okx      bool
		notFound bool
		want     string
	}{
		{"missing", false, true, "nexus/prod/missing"},
		{"okx/partial", true, true, "passphrase"},
		{"okx/notjson", true, false, "not a JSON object"},
		{"denied", false, false, "instance role's policy"},
		{"binary", false, false, "binary"},
	} {
		var err error
		if c.okx {
			_, err = st.OKX(c.ref)
		} else {
			_, err = st.Secret(c.ref)
		}
		if err == nil {
			t.Fatalf("%s: no error", c.ref)
		}
		if errors.Is(err, ErrNotFound) != c.notFound {
			t.Errorf("%s: ErrNotFound=%v: %v", c.ref, !c.notFound, err)
		}
		if !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v (want %q)", c.ref, err, c.want)
		}
		if strings.Contains(err.Error(), "TOPSECRET") {
			t.Errorf("%s: error leaks the secret: %v", c.ref, err)
		}
	}
}

func TestAWSStoreRetriesThrottlingAnd5xx(t *testing.T) {
	f, st := newFake(t, nil, time.Now)
	f.fail["nexus/prod/fix/fxcubic-t"] = []int{503, 400}
	if v, err := st.Secret("fix/fxcubic-t"); err != nil || v != "s3cret-fix" {
		t.Fatalf("%q %v", v, err)
	}
	if n := f.calls.Load(); n != 3 {
		t.Fatalf("calls %d, want 3", n)
	}
	f.fail["nexus/prod/fix/json"] = []int{503, 503, 503}
	if _, err := st.Secret("fix/json"); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("want 503 after 3 attempts: %v", err)
	}
}

func TestAWSStoreEnvCredentialsFirst(t *testing.T) {
	env := map[string]string{"AWS_ACCESS_KEY_ID": "AKIAENV", "AWS_SECRET_ACCESS_KEY": "envsecret"}
	f, st := newFake(t, env, time.Now)
	if _, err := st.Secret("fix/fxcubic-t"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.lastAuth, "Credential=AKIAENV/") || f.lastToken != "" {
		t.Fatalf("env creds not used: %s", f.lastAuth)
	}
	if f.imdsCalls.Load() != 0 {
		t.Fatal("IMDS called although env credentials exist")
	}
}

func TestAWSStoreRefreshesRoleCredentials(t *testing.T) {
	var mu sync.Mutex
	clock := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	now := func() time.Time { mu.Lock(); defer mu.Unlock(); return clock }
	f, st := newFake(t, nil, now)
	if _, err := st.Secret("fix/fxcubic-t"); err != nil {
		t.Fatal(err)
	}
	// 56 minutes later the role credentials (1 h) are within 5 min of expiry.
	mu.Lock()
	clock = clock.Add(56 * time.Minute)
	mu.Unlock()
	if _, err := st.Secret("fix/json"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(f.lastAuth, "Credential=ASIAROLE2/") {
		t.Fatalf("credentials not refreshed: %s", f.lastAuth)
	}
}

func TestAWSStoreNoCredentials(t *testing.T) {
	st, err := NewAWSStore(AWSConfig{
		Region: "ap-south-1", Endpoint: "http://127.0.0.1:1", IMDSEndpoint: "http://127.0.0.1:1",
		Lookup: func(string) (string, bool) { return "", false },
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = st.Secret("x")
	if err == nil || !strings.Contains(err.Error(), "no credentials") {
		t.Fatalf("got %v", err)
	}
}

func TestAWSStoreConfig(t *testing.T) {
	if _, err := NewAWSStore(AWSConfig{}); err == nil {
		t.Fatal("region required")
	}
	if _, err := NewAWSStore(AWSConfig{Region: "ap-south-1", Endpoint: "http://secrets.example.com"}); err == nil {
		t.Fatal("plain http to a remote host accepted")
	}
	st, err := NewAWSStore(AWSConfig{Region: "ap-south-1"})
	if err != nil || st.endpoint.String() != "https://secretsmanager.ap-south-1.amazonaws.com/" {
		t.Fatalf("%v %v", st, err)
	}
	if s := fmt.Sprintf("%v %#v", awsCreds{SecretAccessKey: "x"}, awsCreds{SecretAccessKey: "x"}); strings.Contains(s, "x}") {
		t.Fatalf("creds printed: %s", s)
	}
}

var uuidRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

var writeTargets = map[string]bool{"secretsmanager.PutSecretValue": true, "secretsmanager.CreateSecret": true}

func (f *fakeAWS) write(w http.ResponseWriter, target, id, name, val string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.writes = append(f.writes, target)
	switch {
	case id == "nexus/prod/denied" || name == "nexus/prod/denied":
		w.WriteHeader(400)
		fmt.Fprint(w, `{"__type":"AccessDeniedException","Message":"not authorized"}`)
	case target == "secretsmanager.PutSecretValue":
		if _, ok := f.secrets[id]; !ok {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"com.amazonaws.secretsmanager#ResourceNotFoundException","message":"not found"}`)
			return
		}
		f.secrets[id] = val
		fmt.Fprintf(w, `{"Name":%q}`, id)
	default:
		if _, ok := f.secrets[name]; ok {
			w.WriteHeader(400)
			fmt.Fprint(w, `{"__type":"ResourceExistsException","message":"exists"}`)
			return
		}
		f.secrets[name] = val
		fmt.Fprintf(w, `{"Name":%q}`, name)
	}
}

func TestAWSStorePutSecret(t *testing.T) {
	f, st := newFake(t, nil, time.Now)
	ctx := context.Background()
	// Cached value is replaced by the new one.
	if v, _ := st.Secret("fix/fxcubic-t"); v != "s3cret-fix" {
		t.Fatal(v)
	}
	if err := st.PutSecret(ctx, "fix/fxcubic-t", "new-pass-1"); err != nil {
		t.Fatal(err)
	}
	if v, _ := st.Secret("fix/fxcubic-t"); v != "new-pass-1" {
		t.Fatalf("after put: %q", v)
	}
	// A secret that does not exist yet is created.
	if err := st.PutSecret(ctx, "fix/fxcubic-q", "new-pass-2"); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	got, writes := f.secrets["nexus/prod/fix/fxcubic-q"], strings.Join(f.writes, ",")
	f.mu.Unlock()
	if got != "new-pass-2" || writes != "secretsmanager.PutSecretValue,secretsmanager.PutSecretValue,secretsmanager.CreateSecret" {
		t.Fatalf("stored %q, calls %s", got, writes)
	}
	// Forget reads the current value again.
	f.mu.Lock()
	f.secrets["nexus/prod/fix/fxcubic-q"] = "rotated"
	f.mu.Unlock()
	st.Forget("fix/fxcubic-q")
	if v, _ := st.Secret("fix/fxcubic-q"); v != "rotated" {
		t.Fatalf("after forget: %q", v)
	}
	// Errors never contain the value.
	err := st.PutSecret(ctx, "denied", "TOPSECRET-value")
	if err == nil || strings.Contains(err.Error(), "TOPSECRET") || !strings.Contains(err.Error(), "PutSecretValue") {
		t.Fatalf("denied: %v", err)
	}
	if err := st.PutSecret(ctx, "fix/x", ""); err == nil {
		t.Fatal("empty value accepted")
	}
}
