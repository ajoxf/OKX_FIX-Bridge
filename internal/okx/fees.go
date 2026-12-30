package okx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"

	"github.com/shopspring/decimal"
)

// SpotFees is an account's spot taker fee by OKX fee group, as a fraction
// charged (0.001 = 0.1%). OKX takes a spot buy's fee in the coin bought, so
// Nexus buys that much more (GrossUpBuy) for the account to receive exactly
// the quantity the client asked for.
type SpotFees struct {
	// Max is the highest taker fee of any group: used when an instrument's
	// group is unknown, so the account never receives less than asked.
	Max     decimal.Decimal
	ByGroup map[string]decimal.Decimal
}

// Taker returns the taker fee for an instrument's fee group.
func (f SpotFees) Taker(group string) decimal.Decimal {
	if v, ok := f.ByGroup[group]; ok && group != "" {
		return v
	}
	return f.Max
}

// charged turns an OKX rate (negative = commission, positive = rebate) into
// the fraction charged; rebates and unreadable rates charge nothing.
func charged(s string) (decimal.Decimal, bool) {
	if s == "" {
		return decimal.Zero, false
	}
	d, err := decimal.NewFromString(s)
	if err != nil {
		return decimal.Zero, false
	}
	if d.IsNegative() {
		return d.Neg(), true
	}
	return decimal.Zero, true
}

// ParseSpotFees decodes the data of GET /api/v5/account/trade-fee?instType=SPOT.
func ParseSpotFees(data json.RawMessage) (SpotFees, error) {
	var raw []struct {
		Taker    string `json:"taker"`
		FeeGroup []struct {
			GroupID string `json:"groupId"`
			Taker   string `json:"taker"`
		} `json:"feeGroup"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return SpotFees{}, fmt.Errorf("decode trade fee: %w", err)
	}
	if len(raw) == 0 {
		return SpotFees{}, errors.New("OKX returned no spot fee rate")
	}
	f := SpotFees{ByGroup: map[string]decimal.Decimal{}}
	seen := false
	if v, ok := charged(raw[0].Taker); ok {
		f.Max, seen = v, true
	}
	for _, g := range raw[0].FeeGroup {
		v, ok := charged(g.Taker)
		if !ok {
			continue
		}
		seen = true
		f.ByGroup[g.GroupID] = v
		if v.GreaterThan(f.Max) {
			f.Max = v
		}
	}
	if !seen {
		return SpotFees{}, errors.New("OKX returned no readable spot taker fee")
	}
	if f.Max.GreaterThanOrEqual(decimal.NewFromFloat(0.05)) {
		return SpotFees{}, fmt.Errorf("spot taker fee %s is implausible", f.Max)
	}
	return f, nil
}

// SpotFees reads the account's spot fee rates.
func (c *RESTClient) SpotFees(ctx context.Context, cr Credentials) (SpotFees, error) {
	data, err := c.getSigned(ctx, cr, "/api/v5/account/trade-fee", url.Values{"instType": {"SPOT"}})
	if err != nil {
		return SpotFees{}, err
	}
	return ParseSpotFees(data)
}

// GrossUpBuy is the spot quantity to buy so that, after OKX takes fee (a
// fraction) in the coin bought, at least base is received: base/(1-fee),
// rounded up to the lot size. Other instruments are returned unchanged.
func GrossUpBuy(spec InstrumentSpec, base, fee decimal.Decimal) decimal.Decimal {
	if spec.InstType != "SPOT" || !fee.IsPositive() || !spec.LotSz.IsPositive() {
		return base
	}
	q := base.DivRound(decimal.NewFromInt(1).Sub(fee), 18)
	return q.Div(spec.LotSz).Ceil().Mul(spec.LotSz)
}
