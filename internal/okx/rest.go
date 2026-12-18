package okx

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"
)

// RESTClient is a minimal OKX REST client. This milestone needs only public
// endpoints; signed endpoints arrive with order routing.
type RESTClient struct {
	BaseURL   string // e.g. https://www.okx.com
	Simulated bool   // OKX demo: adds x-simulated-trading: 1
	HTTP      *http.Client
}

type envelope struct {
	Code string          `json:"code"`
	Msg  string          `json:"msg"`
	Data json.RawMessage `json:"data"`
}

// APIError is a non-zero OKX response code.
type APIError struct {
	HTTPStatus int
	Code, Msg  string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("okx http %d code %s: %s", e.HTTPStatus, e.Code, e.Msg)
}

// RateLimited reports whether OKX rejected the call for rate limiting.
func (e *APIError) RateLimited() bool { return e.HTTPStatus == 429 || IsRateLimited(e.Code) }

func (c *RESTClient) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 10 * time.Second}
}

func (c *RESTClient) getPublic(ctx context.Context, path string, q url.Values) (json.RawMessage, error) {
	u := c.BaseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	if c.Simulated {
		req.Header.Set("x-simulated-trading", "1")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, err
	}
	var env envelope
	if err := json.Unmarshal(body, &env); err != nil {
		return nil, fmt.Errorf("okx http %d: decode: %w", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || env.Code != "0" {
		return nil, &APIError{HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg}
	}
	return env.Data, nil
}

// Instruments fetches GET /api/v5/public/instruments for one instType.
func (c *RESTClient) Instruments(ctx context.Context, instType string) ([]InstrumentSpec, error) {
	data, err := c.getPublic(ctx, "/api/v5/public/instruments", url.Values{"instType": {instType}})
	if err != nil {
		return nil, err
	}
	return ParseInstruments(data)
}
