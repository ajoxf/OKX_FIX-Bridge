package okx

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/msglog"
)

// RESTClient is a minimal OKX REST client. This milestone needs only public
// endpoints; signed endpoints arrive with order routing.
type RESTClient struct {
	BaseURL   string // e.g. https://www.okx.com
	Simulated bool   // OKX demo: adds x-simulated-trading: 1
	HTTP      *http.Client
	Clock     *Clock // signing clock synced to OKX (nil: local clock)
	// MsgLog records trade requests and replies for the console (nil:
	// off). Polling (balances, positions, Cancel All After) is not recorded.
	MsgLog *msglog.Log
}

func logREST(reqPath string) bool {
	return strings.HasPrefix(reqPath, "/api/v5/trade/") && !strings.HasPrefix(reqPath, "/api/v5/trade/cancel-all-after")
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

// Credentials for signed REST calls.
type Credentials struct{ APIKey, SecretKey, Passphrase string }

// String redacts.
func (Credentials) String() string { return "Credentials{redacted}" }

// ErrOrderNotFound means OKX has no order with that ID (code 51603).
var ErrOrderNotFound = errors.New("okx: order does not exist")

func (c *RESTClient) getSigned(ctx context.Context, cr Credentials, path string, q url.Values) (json.RawMessage, error) {
	reqPath := path
	if len(q) > 0 {
		reqPath += "?" + q.Encode()
	}
	return c.doSigned(ctx, cr, http.MethodGet, reqPath, nil)
}

func (c *RESTClient) postSigned(ctx context.Context, cr Credentials, path string, body any) (json.RawMessage, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	return c.doSigned(ctx, cr, http.MethodPost, path, b)
}

func (c *RESTClient) doSigned(ctx context.Context, cr Credentials, method, reqPath string, body []byte) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+reqPath, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	kind := method + " " + reqPath
	if i := strings.IndexByte(kind, '?'); i >= 0 {
		kind = kind[:i]
	}
	record := c.MsgLog != nil && logREST(reqPath)
	if record {
		c.MsgLog.RecordOKX("out", "REST", kind, method+" "+reqPath+" "+string(body))
	}
	ts, sig := SignREST(cr.SecretKey, c.Clock.Now(), method, reqPath, string(body))
	req.Header.Set("OK-ACCESS-KEY", cr.APIKey)
	req.Header.Set("OK-ACCESS-SIGN", sig)
	req.Header.Set("OK-ACCESS-TIMESTAMP", ts)
	req.Header.Set("OK-ACCESS-PASSPHRASE", cr.Passphrase)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Simulated {
		req.Header.Set("x-simulated-trading", "1")
	}
	resp, err := c.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	rb, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if record {
		c.MsgLog.RecordOKX("in", "REST", kind, string(rb))
	}
	var env envelope
	if err := json.Unmarshal(rb, &env); err != nil {
		return nil, fmt.Errorf("okx http %d: decode: %w", resp.StatusCode, err)
	}
	if env.Code == "51603" {
		return nil, ErrOrderNotFound
	}
	if resp.StatusCode != http.StatusOK || env.Code != "0" {
		e := &APIError{HTTPStatus: resp.StatusCode, Code: env.Code, Msg: env.Msg}
		// Order ops report the reason per entry (sCode / sMsg).
		var rs []OpResult
		if json.Unmarshal(env.Data, &rs) == nil && len(rs) > 0 && rs[0].SCode != "" && rs[0].SCode != "0" {
			e.Code, e.Msg = rs[0].SCode, rs[0].SMsg
		}
		return nil, e
	}
	return env.Data, nil
}

// GetOrder looks an order up by clOrdId (REST fallback when a WS ack is lost).
func (c *RESTClient) GetOrder(ctx context.Context, cr Credentials, instID, clOrdID string) (OrderUpdate, error) {
	data, err := c.getSigned(ctx, cr, "/api/v5/trade/order", url.Values{"instId": {instID}, "clOrdId": {clOrdID}})
	if err != nil {
		return OrderUpdate{}, err
	}
	var out []OrderUpdate
	if err := json.Unmarshal(data, &out); err != nil {
		return OrderUpdate{}, err
	}
	if len(out) == 0 {
		return OrderUpdate{}, ErrOrderNotFound
	}
	return out[0], nil
}

// AccountInfo is the part of GET /api/v5/account/config that the console's
// connection test checks.
type AccountInfo struct {
	UID     string `json:"uid"`
	Label   string `json:"label"`   // API key label
	Perm    string `json:"perm"`    // e.g. "read_only,trade"
	IP      string `json:"ip"`      // IPs the key is bound to ("" = none)
	PosMode string `json:"posMode"` // net_mode / long_short_mode
	AcctLv  string `json:"acctLv"`  // 1 simple, 2 single-ccy, 3 multi-ccy, 4 portfolio
}

// Can reports whether the key has a permission ("trade", "withdraw").
func (a AccountInfo) Can(perm string) bool {
	for _, p := range strings.Split(a.Perm, ",") {
		if strings.TrimSpace(p) == perm {
			return true
		}
	}
	return false
}

// AccountInfo reads the account and API key settings.
func (c *RESTClient) AccountInfo(ctx context.Context, cr Credentials) (AccountInfo, error) {
	data, err := c.getSigned(ctx, cr, "/api/v5/account/config", nil)
	if err != nil {
		return AccountInfo{}, err
	}
	var out []AccountInfo
	if err := json.Unmarshal(data, &out); err != nil || len(out) == 0 {
		return AccountInfo{}, fmt.Errorf("decode account config: %v", err)
	}
	return out[0], nil
}

// AccountConfig returns the account position mode (net_mode / long_short_mode).
func (c *RESTClient) AccountConfig(ctx context.Context, cr Credentials) (posMode string, err error) {
	data, err := c.getSigned(ctx, cr, "/api/v5/account/config", nil)
	if err != nil {
		return "", err
	}
	var out []struct {
		PosMode string `json:"posMode"`
	}
	if err := json.Unmarshal(data, &out); err != nil || len(out) == 0 {
		return "", fmt.Errorf("decode account config: %v", err)
	}
	return out[0].PosMode, nil
}

// CancelOrder cancels over REST (fallback when no order link is ready).
func (c *RESTClient) CancelOrder(ctx context.Context, cr Credentials, a CancelArgs) error {
	a.InstIDCode = 0 // REST identifies the instrument by instId
	_, err := c.postSigned(ctx, cr, "/api/v5/trade/cancel-order", a)
	return err
}

// CancelAllAfter arms (timeOut 10..120 s) or disarms (0) OKX's dead-man
// switch: if it is not renewed within timeOut, OKX cancels every open order
// of the account.
func (c *RESTClient) CancelAllAfter(ctx context.Context, cr Credentials, timeOut int) error {
	_, err := c.postSigned(ctx, cr, "/api/v5/trade/cancel-all-after", map[string]string{"timeOut": fmt.Sprint(timeOut)})
	return err
}

// PendingOrders lists open orders (GET /api/v5/trade/orders-pending), all
// pages.
func (c *RESTClient) PendingOrders(ctx context.Context, cr Credentials) ([]OrderUpdate, error) {
	var all []OrderUpdate
	after := ""
	for page := 0; page < 100; page++ {
		q := url.Values{"limit": {"100"}}
		if after != "" {
			q.Set("after", after)
		}
		data, err := c.getSigned(ctx, cr, "/api/v5/trade/orders-pending", q)
		if err != nil {
			return nil, err
		}
		var out []OrderUpdate
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, err
		}
		all = append(all, out...)
		if len(out) < 100 {
			return all, nil
		}
		after = out[len(out)-1].OrdID
	}
	return all, nil
}

// Fill is one transaction from the fills endpoints. Sizes are OKX units.
type Fill struct {
	InstID   string `json:"instId"`
	InstType string `json:"instType"`
	TradeID  string `json:"tradeId"`
	OrdID    string `json:"ordId"`
	ClOrdID  string `json:"clOrdId"`
	BillID   string `json:"billId"`
	Side     string `json:"side"`
	FillPx   string `json:"fillPx"`
	FillSz   string `json:"fillSz"`
	ExecType string `json:"execType"` // T taker, M maker
	Fee      string `json:"fee"`      // negative = charged, positive = rebate
	FeeCcy   string `json:"feeCcy"`
	Ts       string `json:"ts"`
}

// Fills lists transactions of the last 3 days (GET /api/v5/trade/fills),
// newest first, all pages since the given time.
func (c *RESTClient) Fills(ctx context.Context, cr Credentials, since time.Time) ([]Fill, error) {
	var all []Fill
	after := ""
	for page := 0; page < 100; page++ {
		q := url.Values{"limit": {"100"}, "begin": {fmt.Sprint(since.UnixMilli())}}
		if after != "" {
			q.Set("after", after)
		}
		data, err := c.getSigned(ctx, cr, "/api/v5/trade/fills", q)
		if err != nil {
			return nil, err
		}
		var out []Fill
		if err := json.Unmarshal(data, &out); err != nil {
			return nil, err
		}
		all = append(all, out...)
		if len(out) < 100 {
			return all, nil
		}
		after = out[len(out)-1].BillID
	}
	return all, nil
}

// Balance is the account summary of GET /api/v5/account/balance.
type Balance struct {
	TotalEq string          `json:"totalEq"` // USD
	AdjEq   string          `json:"adjEq"`   // USD; empty in simple (cash) mode
	Imr     string          `json:"imr"`     // initial margin requirement, USD
	UTime   string          `json:"uTime"`
	Details []BalanceDetail `json:"details"`
}

// BalanceDetail is one currency of a Balance.
type BalanceDetail struct {
	Ccy      string `json:"ccy"`
	CashBal  string `json:"cashBal"`
	Eq       string `json:"eq"`
	AvailBal string `json:"availBal"`
	// Spot average cost (USD) and unrealized PnL (USD) OKX keeps per coin.
	OpenAvgPx string `json:"openAvgPx"`
	SpotUpl   string `json:"spotUpl"`
}

// Position is one entry of GET /api/v5/account/positions (net mode: pos is
// signed, in contracts).
type Position struct {
	InstID   string `json:"instId"`
	InstType string `json:"instType"`
	Pos      string `json:"pos"`
	PosSide  string `json:"posSide"`
	UTime    string `json:"uTime"`
	AvgPx    string `json:"avgPx"` // average open price
	Upl      string `json:"upl"`   // unrealized PnL (margin currency, e.g. USDT)
}

// Balance reads the account balance.
func (c *RESTClient) Balance(ctx context.Context, cr Credentials) (Balance, error) {
	data, err := c.getSigned(ctx, cr, "/api/v5/account/balance", nil)
	if err != nil {
		return Balance{}, err
	}
	var out []Balance
	if err := json.Unmarshal(data, &out); err != nil {
		return Balance{}, err
	}
	if len(out) == 0 {
		return Balance{}, errors.New("okx: empty balance")
	}
	return out[0], nil
}

// Positions reads open derivative positions.
func (c *RESTClient) Positions(ctx context.Context, cr Credentials) ([]Position, error) {
	data, err := c.getSigned(ctx, cr, "/api/v5/account/positions", nil)
	if err != nil {
		return nil, err
	}
	var out []Position
	return out, json.Unmarshal(data, &out)
}

// PriceLimit is OKX's price band for an instrument: orders priced outside
// it are refused (sCode 51137 / 51138).
type PriceLimit struct {
	BuyLmt, SellLmt decimal.Decimal
	Enabled         bool
	Ts              time.Time
}

// PriceLimit reads GET /api/v5/public/price-limit for one instrument.
func (c *RESTClient) PriceLimit(ctx context.Context, instID string) (PriceLimit, error) {
	data, err := c.getPublic(ctx, "/api/v5/public/price-limit", url.Values{"instId": {instID}})
	if err != nil {
		return PriceLimit{}, err
	}
	return ParsePriceLimit(data)
}

// ParsePriceLimit decodes the data of a price-limit response.
func ParsePriceLimit(data json.RawMessage) (PriceLimit, error) {
	var raw []struct {
		BuyLmt  string `json:"buyLmt"`
		SellLmt string `json:"sellLmt"`
		Ts      string `json:"ts"`
		Enabled *bool  `json:"enabled"`
	}
	if err := json.Unmarshal(data, &raw); err != nil || len(raw) == 0 {
		return PriceLimit{}, fmt.Errorf("decode price limit: %v", err)
	}
	r := raw[0]
	var pl PriceLimit
	pl.Enabled = r.Enabled == nil || *r.Enabled
	if !pl.Enabled {
		return pl, nil
	}
	b, err1 := decimal.NewFromString(r.BuyLmt)
	s, err2 := decimal.NewFromString(r.SellLmt)
	if err1 != nil || err2 != nil || !b.IsPositive() || !s.IsPositive() {
		return PriceLimit{}, fmt.Errorf("price limit %q/%q unreadable", r.BuyLmt, r.SellLmt)
	}
	pl.BuyLmt, pl.SellLmt = b, s
	if ms, err := strconv.ParseInt(r.Ts, 10, 64); err == nil {
		pl.Ts = time.UnixMilli(ms)
	}
	return pl, nil
}
