package okx

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/shopspring/decimal"
)

// InstrumentSpec is the subset of GET /api/v5/public/instruments the bridge
// uses. All numbers stay decimals parsed from OKX's own strings, so nothing
// is ever printed from a float (no "1e-08").
type InstrumentSpec struct {
	InstID string
	// InstIDCode is OKX's numeric instrument code (0 when OKX has none). OKX
	// requires it instead of instId on WebSocket order, amend and cancel
	// requests; it can differ between live and demo trading.
	InstIDCode int64
	// FeeGroup is OKX's fee group of the instrument (groupId), "" if none.
	FeeGroup string
	InstType string // SPOT, SWAP, FUTURES
	State    string // live, suspend, preopen, test
	TickSz   decimal.Decimal
	LotSz    decimal.Decimal // SPOT: base units; SWAP/FUTURES: contracts
	MinSz    decimal.Decimal // same unit as LotSz
	CtVal    decimal.Decimal // SWAP/FUTURES: base units per contract
	CtValCcy string
	CtType   string // linear, inverse
	// Problem says why Nexus cannot trade this instrument (e.g. an inverse
	// contract, or a field OKX left empty); "" when it can. The list OKX
	// returns covers every instrument of a type, most of them not
	// configured, so one unusable instrument must not stop the others.
	Problem string
}

type rawInstrument struct {
	InstID     string          `json:"instId"`
	InstIDCode json.RawMessage `json:"instIdCode"`
	GroupID    json.RawMessage `json:"groupId"`
	InstType   string          `json:"instType"`
	State      string          `json:"state"`
	TickSz     string          `json:"tickSz"`
	LotSz      string          `json:"lotSz"`
	MinSz      string          `json:"minSz"`
	CtVal      string          `json:"ctVal"`
	CtValCcy   string          `json:"ctValCcy"`
	CtType     string          `json:"ctType"`
}

// ParseInstruments decodes the data array of a public/instruments response.
func ParseInstruments(data json.RawMessage) ([]InstrumentSpec, error) {
	var raw []rawInstrument
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("decode instruments: %w", err)
	}
	out := make([]InstrumentSpec, 0, len(raw))
	for _, r := range raw {
		s := InstrumentSpec{InstID: r.InstID, InstType: r.InstType, State: r.State, CtValCcy: r.CtValCcy, CtType: r.CtType,
			InstIDCode: parseCode(r.InstIDCode), FeeGroup: strings.Trim(strings.TrimSpace(string(r.GroupID)), `"`)}
		if s.FeeGroup == "null" {
			s.FeeGroup = ""
		}
		if err := s.parseNumbers(r); err != nil {
			s.Problem = err.Error()
		} else if err := s.Validate(); err != nil {
			s.Problem = err.Error()
		}
		out = append(out, s)
	}
	return out, nil
}

// parseCode reads instIdCode, sent as a JSON number (or a string); null,
// missing or unreadable gives 0 (none).
func parseCode(raw json.RawMessage) int64 {
	t := strings.Trim(strings.TrimSpace(string(raw)), `"`)
	if t == "" || t == "null" {
		return 0
	}
	n, err := strconv.ParseInt(t, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func (s *InstrumentSpec) parseNumbers(r rawInstrument) error {
	var err error
	if s.TickSz, err = decimal.NewFromString(r.TickSz); err != nil {
		return fmt.Errorf("%s tickSz %q: %w", r.InstID, r.TickSz, err)
	}
	if s.LotSz, err = decimal.NewFromString(r.LotSz); err != nil {
		return fmt.Errorf("%s lotSz %q: %w", r.InstID, r.LotSz, err)
	}
	if s.MinSz, err = decimal.NewFromString(r.MinSz); err != nil {
		return fmt.Errorf("%s minSz %q: %w", r.InstID, r.MinSz, err)
	}
	if r.CtVal != "" {
		if s.CtVal, err = decimal.NewFromString(r.CtVal); err != nil {
			return fmt.Errorf("%s ctVal %q: %w", r.InstID, r.CtVal, err)
		}
	}
	return nil
}

// Validate checks the spec is usable for conversion.
func (s InstrumentSpec) Validate() error {
	if !s.TickSz.IsPositive() || !s.LotSz.IsPositive() || !s.MinSz.IsPositive() {
		return fmt.Errorf("%s: tickSz, lotSz and minSz must be > 0", s.InstID)
	}
	if s.IsDerivative() {
		if !s.CtVal.IsPositive() {
			return fmt.Errorf("%s: ctVal must be > 0 for %s", s.InstID, s.InstType)
		}
		if s.CtType == "inverse" {
			return fmt.Errorf("%s: inverse contracts are not supported", s.InstID)
		}
	}
	return nil
}

// IsDerivative reports whether sz is denominated in contracts.
func (s InstrumentSpec) IsDerivative() bool { return s.InstType == "SWAP" || s.InstType == "FUTURES" }

// Size errors. The bridge rejects rather than silently resizing a client order.
var (
	ErrNotPositive    = errors.New("quantity must be > 0")
	ErrBelowMinimum   = errors.New("quantity below OKX minimum size")
	ErrNotLotMultiple = errors.New("quantity is not a whole multiple of the OKX lot size")
)

// BaseToSz converts a base-unit quantity (e.g. 0.5 BTC) into OKX sz:
// unchanged for SPOT, contracts (qty / ctVal) for SWAP and FUTURES.
// It never rounds: a quantity that does not land exactly on the lot grid is
// rejected so the executed size always equals the requested size.
func (s InstrumentSpec) BaseToSz(base decimal.Decimal) (decimal.Decimal, error) {
	if !base.IsPositive() {
		return decimal.Zero, ErrNotPositive
	}
	sz := base
	if s.IsDerivative() {
		sz = base.Div(s.CtVal)
		// Div rounds at DivisionPrecision; confirm the result is exact.
		if !sz.Mul(s.CtVal).Equal(base) {
			return decimal.Zero, fmt.Errorf("%w: %s %s is not a whole number of %s contracts",
				ErrNotLotMultiple, base, s.InstID, s.CtVal)
		}
	}
	if sz.LessThan(s.MinSz) {
		return decimal.Zero, fmt.Errorf("%w: %s < %s", ErrBelowMinimum, sz, s.MinSz)
	}
	if !sz.Mod(s.LotSz).IsZero() {
		return decimal.Zero, fmt.Errorf("%w: %s (lot %s)", ErrNotLotMultiple, sz, s.LotSz)
	}
	return sz, nil
}

// SzToBase converts OKX sz (or fillSz / accFillSz) back to base units.
func (s InstrumentSpec) SzToBase(sz decimal.Decimal) decimal.Decimal {
	if s.IsDerivative() {
		return sz.Mul(s.CtVal)
	}
	return sz
}

// FormatSz renders sz with the lot size's precision.
func (s InstrumentSpec) FormatSz(sz decimal.Decimal) string {
	return sz.StringFixed(places(s.LotSz))
}

// ErrOffTick is returned when a limit price is not on OKX's tick grid.
var ErrOffTick = errors.New("price is not a multiple of the OKX tick size")

// CheckPrice verifies px is positive and on the tick grid and returns it
// formatted with the tick's precision. Off-tick prices are rejected rather
// than rounded, so the bridge never trades at a price the Hub did not send.
func (s InstrumentSpec) CheckPrice(px decimal.Decimal) (string, error) {
	if !px.IsPositive() {
		return "", errors.New("price must be > 0")
	}
	if !px.Mod(s.TickSz).IsZero() {
		return "", fmt.Errorf("%w: %s (tick %s)", ErrOffTick, px, s.TickSz)
	}
	return px.StringFixed(places(s.TickSz)), nil
}

// places returns the number of decimal places in d (e.g. 0.01 -> 2, 1 -> 0).
func places(d decimal.Decimal) int32 {
	var e int32
	for e < 18 && !d.Shift(e).Equal(d.Shift(e).Truncate(0)) {
		e++
	}
	return e
}
