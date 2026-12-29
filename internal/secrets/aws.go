package secrets

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// AWSConfig configures AWSStore.
type AWSConfig struct {
	// Region of the secrets, e.g. "ap-south-1". Required.
	Region string
	// Prefix is put in front of every reference: prefix "nexus/prod/" and
	// reference "okx/sub-01" read the secret "nexus/prod/okx/sub-01".
	Prefix string
	// Endpoint overrides https://secretsmanager.<region>.amazonaws.com, e.g.
	// for a VPC endpoint. It must be https (plain http only on loopback, for
	// tests).
	Endpoint string

	// For tests; zero values use the real defaults.
	HTTP         *http.Client
	IMDSEndpoint string // default http://169.254.169.254
	Lookup       func(string) (string, bool)
	Now          func() time.Time
}

// AWSStore reads secrets from AWS Secrets Manager.
//
// Credentials, in order: AWS_ACCESS_KEY_ID / AWS_SECRET_ACCESS_KEY
// (+ AWS_SESSION_TOKEN) from the environment, else the EC2 instance role via
// IMDSv2. Production runs on the instance role, so no key exists on disk.
//
// Secret formats:
//   - single values (FIX passwords, Postgres DSN): the secret text itself,
//     or a JSON object {"value": "..."};
//   - OKX keys: a JSON object {"api_key", "secret_key", "passphrase"}.
//
// Values are read once and kept in memory; rotating a key takes a restart
// or a failover to a freshly started standby (docs/OPERATIONS.md).
type AWSStore struct {
	cfg      AWSConfig
	endpoint *url.URL

	mu    sync.Mutex
	creds awsCreds
	cache map[string]string
}

// NewAWSStore checks the config; it makes no network call.
func NewAWSStore(cfg AWSConfig) (*AWSStore, error) {
	if cfg.Region == "" {
		return nil, errors.New("aws secrets: region is required")
	}
	ep := cfg.Endpoint
	if ep == "" {
		ep = "https://secretsmanager." + cfg.Region + ".amazonaws.com"
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return nil, fmt.Errorf("aws secrets: bad endpoint %q", ep)
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && isLoopback(u.Hostname())) {
		return nil, fmt.Errorf("aws secrets: endpoint %q must use https", ep)
	}
	if u.Path == "" {
		u.Path = "/"
	}
	if cfg.HTTP == nil {
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second}
	}
	if cfg.IMDSEndpoint == "" {
		cfg.IMDSEndpoint = "http://169.254.169.254"
	}
	if cfg.Lookup == nil {
		cfg.Lookup = os.LookupEnv
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &AWSStore{cfg: cfg, endpoint: u, cache: map[string]string{}}, nil
}

func isLoopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// Secret implements Store.
func (s *AWSStore) Secret(ref string) (string, error) {
	raw, err := s.get(ref)
	if err != nil {
		return "", err
	}
	if strings.HasPrefix(strings.TrimSpace(raw), "{") {
		var v struct {
			Value *string `json:"value"`
		}
		if json.Unmarshal([]byte(raw), &v) == nil && v.Value != nil {
			raw = *v.Value
		}
	}
	if raw == "" {
		return "", fmt.Errorf("%w: %s is empty", ErrNotFound, ref)
	}
	return raw, nil
}

// OKX implements Store.
func (s *AWSStore) OKX(ref string) (OKXCredentials, error) {
	raw, err := s.get(ref)
	if err != nil {
		return OKXCredentials{}, err
	}
	var v struct {
		APIKey     string `json:"api_key"`
		SecretKey  string `json:"secret_key"`
		Passphrase string `json:"passphrase"`
	}
	if err := json.Unmarshal([]byte(raw), &v); err != nil {
		// Never include the text: it is the secret.
		return OKXCredentials{}, fmt.Errorf("aws secrets: %s is not a JSON object with api_key, secret_key and passphrase", ref)
	}
	var missing []string
	if v.APIKey == "" {
		missing = append(missing, "api_key")
	}
	if v.SecretKey == "" {
		missing = append(missing, "secret_key")
	}
	if v.Passphrase == "" {
		missing = append(missing, "passphrase")
	}
	if len(missing) > 0 {
		return OKXCredentials{}, fmt.Errorf("%w: %s has no %s", ErrNotFound, ref, strings.Join(missing, ", "))
	}
	return OKXCredentials{APIKey: v.APIKey, SecretKey: v.SecretKey, Passphrase: v.Passphrase}, nil
}

// get returns the secret text for ref, from memory or from AWS.
func (s *AWSStore) get(ref string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if v, ok := s.cache[ref]; ok {
		return v, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	name := s.cfg.Prefix + ref
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return "", fmt.Errorf("aws secrets: %s: %w", name, ctx.Err())
			case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
			}
		}
		var v string
		var retry bool
		v, retry, err = s.fetch(ctx, name)
		if err == nil {
			s.cache[ref] = v
			return v, nil
		}
		if !retry {
			return "", err
		}
	}
	return "", err
}

// awsError is Secrets Manager's JSON error body.
type awsError struct {
	Type    string `json:"__type"`
	Message string `json:"message"`
	Msg     string `json:"Message"`
}

// fetch makes one GetSecretValue call. retry reports whether a new attempt
// may succeed (network error, throttling, AWS 5xx).
func (s *AWSStore) fetch(ctx context.Context, name string) (val string, retry bool, err error) {
	cr, err := s.credentials(ctx)
	if err != nil {
		return "", true, err
	}
	body, _ := json.Marshal(map[string]string{"SecretId": name})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", "secretsmanager.GetSecretValue")
	signV4(req, body, cr, s.cfg.Region, "secretsmanager", s.cfg.Now())
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("aws secrets: %s: %w", name, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", true, fmt.Errorf("aws secrets: %s: %w", name, err)
	}
	if resp.StatusCode != http.StatusOK {
		var e awsError
		_ = json.Unmarshal(data, &e)
		typ := e.Type
		if i := strings.LastIndexByte(typ, '#'); i >= 0 {
			typ = typ[i+1:]
		}
		msg := e.Message
		if msg == "" {
			msg = e.Msg
		}
		switch {
		case typ == "ResourceNotFoundException":
			return "", false, fmt.Errorf("%w: aws secret %s", ErrNotFound, name)
		case typ == "AccessDeniedException":
			return "", false, fmt.Errorf("aws secrets: access denied to %s: check the instance role's policy (secretsmanager:GetSecretValue, and kms:Decrypt for a customer key): %s", name, msg)
		case typ == "ExpiredTokenException" || typ == "UnrecognizedClientException" || typ == "InvalidSignatureException":
			s.creds = awsCreds{} // fetch fresh credentials on retry
			return "", true, fmt.Errorf("aws secrets: %s: %s: %s", name, typ, msg)
		case typ == "ThrottlingException" || resp.StatusCode >= 500:
			return "", true, fmt.Errorf("aws secrets: %s: %s %s: %s", name, resp.Status, typ, msg)
		default:
			return "", false, fmt.Errorf("aws secrets: %s: %s %s: %s", name, resp.Status, typ, msg)
		}
	}
	var out struct {
		SecretString *string `json:"SecretString"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		return "", false, fmt.Errorf("aws secrets: %s: unreadable response", name)
	}
	if out.SecretString == nil {
		return "", false, fmt.Errorf("aws secrets: %s holds binary data; store it as text", name)
	}
	return *out.SecretString, false, nil
}

// credentials returns valid credentials, refreshing them 5 minutes before
// they expire. Caller holds s.mu.
func (s *AWSStore) credentials(ctx context.Context) (awsCreds, error) {
	now := s.cfg.Now()
	if s.creds.AccessKeyID != "" && (s.creds.Expires.IsZero() || now.Before(s.creds.Expires.Add(-5*time.Minute))) {
		return s.creds, nil
	}
	look := s.cfg.Lookup
	id, _ := look("AWS_ACCESS_KEY_ID")
	key, _ := look("AWS_SECRET_ACCESS_KEY")
	if id != "" && key != "" {
		tok, _ := look("AWS_SESSION_TOKEN")
		s.creds = awsCreds{AccessKeyID: id, SecretAccessKey: key, SessionToken: tok}
		return s.creds, nil
	}
	cr, err := s.imdsCredentials(ctx)
	if err != nil {
		return awsCreds{}, fmt.Errorf("aws secrets: no credentials (no AWS_ACCESS_KEY_ID and no EC2 instance role): %w", err)
	}
	s.creds = cr
	return cr, nil
}

// imdsCredentials reads the instance role's credentials with IMDSv2.
func (s *AWSStore) imdsCredentials(ctx context.Context) (awsCreds, error) {
	base := strings.TrimRight(s.cfg.IMDSEndpoint, "/")
	c := &http.Client{Timeout: 2 * time.Second, Transport: s.cfg.HTTP.Transport}

	req, _ := http.NewRequestWithContext(ctx, http.MethodPut, base+"/latest/api/token", nil)
	req.Header.Set("X-aws-ec2-metadata-token-ttl-seconds", "21600")
	tok, err := imdsDo(c, req)
	if err != nil {
		return awsCreds{}, fmt.Errorf("instance metadata token: %w", err)
	}
	get := func(path string) (string, error) {
		r, _ := http.NewRequestWithContext(ctx, http.MethodGet, base+path, nil)
		r.Header.Set("X-aws-ec2-metadata-token", tok)
		return imdsDo(c, r)
	}
	roles, err := get("/latest/meta-data/iam/security-credentials/")
	if err != nil {
		return awsCreds{}, fmt.Errorf("instance role: %w", err)
	}
	sc := bufio.NewScanner(strings.NewReader(roles))
	role := ""
	if sc.Scan() {
		role = strings.TrimSpace(sc.Text())
	}
	if role == "" {
		return awsCreds{}, errors.New("this EC2 instance has no IAM role attached")
	}
	doc, err := get("/latest/meta-data/iam/security-credentials/" + url.PathEscape(role))
	if err != nil {
		return awsCreds{}, fmt.Errorf("instance role %s: %w", role, err)
	}
	var v struct {
		Code            string
		AccessKeyID     string `json:"AccessKeyId"`
		SecretAccessKey string
		Token           string
		Expiration      time.Time
	}
	if err := json.Unmarshal([]byte(doc), &v); err != nil || v.Code != "Success" || v.AccessKeyID == "" {
		return awsCreds{}, fmt.Errorf("instance role %s: credentials not available (code %q)", role, v.Code)
	}
	return awsCreds{AccessKeyID: v.AccessKeyID, SecretAccessKey: v.SecretAccessKey, SessionToken: v.Token, Expires: v.Expiration}, nil
}

func imdsDo(c *http.Client, req *http.Request) (string, error) {
	resp, err := c.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%s", resp.Status)
	}
	return string(b), nil
}

// Forget implements Refresher.
func (s *AWSStore) Forget(ref string) {
	s.mu.Lock()
	delete(s.cache, ref)
	s.mu.Unlock()
}

// PutSecret implements Writer: it stores value as the secret's text
// (PutSecretValue, or CreateSecret when the secret does not exist yet).
// Errors never contain the value.
func (s *AWSStore) PutSecret(ctx context.Context, ref, value string) error {
	if value == "" {
		return errors.New("aws secrets: empty value")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	name := s.cfg.Prefix + ref
	put := func(target string, body map[string]string) (string, error) {
		var err error
		var typ string
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return "", fmt.Errorf("aws secrets: %s: %w", name, ctx.Err())
				case <-time.After(time.Duration(attempt) * 500 * time.Millisecond):
				}
			}
			var retry bool
			typ, retry, err = s.write(ctx, target, name, body)
			if err == nil || !retry {
				return typ, err
			}
		}
		return typ, err
	}
	// AWS requires a ClientRequestToken on writes (the SDKs add one); the
	// same token on a retry makes the retry idempotent.
	typ, err := put("secretsmanager.PutSecretValue", map[string]string{"SecretId": name, "SecretString": value, "ClientRequestToken": newUUID()})
	if typ == "ResourceNotFoundException" {
		_, err = put("secretsmanager.CreateSecret", map[string]string{"Name": name, "SecretString": value, "ClientRequestToken": newUUID(),
			"Description": "Nexus FIX Bridge: FIX session password (set in the console)"})
	}
	if err != nil {
		return err
	}
	s.cache[ref] = value
	return nil
}

// write makes one Secrets Manager call that changes a secret. It returns
// the AWS error type, if any, and whether a retry may succeed. Caller holds
// s.mu.
func (s *AWSStore) write(ctx context.Context, target, name string, payload map[string]string) (typ string, retry bool, err error) {
	cr, err := s.credentials(ctx)
	if err != nil {
		return "", true, err
	}
	body, _ := json.Marshal(payload)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.endpoint.String(), bytes.NewReader(body))
	if err != nil {
		return "", false, fmt.Errorf("aws secrets: %s: bad request", name)
	}
	req.Header.Set("Content-Type", "application/x-amz-json-1.1")
	req.Header.Set("X-Amz-Target", target)
	signV4(req, body, cr, s.cfg.Region, "secretsmanager", s.cfg.Now())
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		return "", true, fmt.Errorf("aws secrets: %s: %s failed: %w", name, target, err)
	}
	defer resp.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusOK {
		return "", false, nil
	}
	var e awsError
	_ = json.Unmarshal(data, &e)
	typ = e.Type
	if i := strings.LastIndexByte(typ, '#'); i >= 0 {
		typ = typ[i+1:]
	}
	msg := e.Message
	if msg == "" {
		msg = e.Msg
	}
	switch {
	case typ == "ResourceNotFoundException":
		return typ, false, fmt.Errorf("%w: aws secret %s", ErrNotFound, name)
	case typ == "AccessDeniedException":
		return typ, false, fmt.Errorf("aws secrets: access denied to %s: the instance role needs secretsmanager:PutSecretValue and secretsmanager:CreateSecret on it (docs/OPERATIONS.md)", name)
	case typ == "ExpiredTokenException" || typ == "UnrecognizedClientException" || typ == "InvalidSignatureException":
		s.creds = awsCreds{}
		return typ, true, fmt.Errorf("aws secrets: %s: %s", name, typ)
	case typ == "ThrottlingException" || resp.StatusCode >= 500:
		return typ, true, fmt.Errorf("aws secrets: %s: %s %s", name, resp.Status, typ)
	default:
		// msg is AWS's text about the request, never the value.
		return typ, false, fmt.Errorf("aws secrets: %s: %s %s: %s", name, resp.Status, typ, msg)
	}
}

// newUUID returns a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
