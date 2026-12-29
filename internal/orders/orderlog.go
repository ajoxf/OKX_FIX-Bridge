package orders

import (
	"strconv"
	"sync"
	"time"
)

// OrderRow is one counterparty order as the Orders tab shows it: its latest
// state from the reports Nexus sent.
type OrderRow struct {
	Key      string    `json:"key"` // session|ClOrdID (unique per row)
	Session  string    `json:"session"`
	ClOrdID  string    `json:"cl_ord_id"`
	OrderID  string    `json:"order_id"` // OKX ordId, or NONE
	Client   string    `json:"client"`
	Symbol   string    `json:"symbol"`
	Side     string    `json:"side"`
	Type     string    `json:"type"` // market, limit IOC, limit FOK, limit GTC, ...
	Qty      string    `json:"qty"`
	Price    string    `json:"price"`
	Status   string    `json:"status"` // working, part filled, filled, cancelled, rejected, replaced
	Filled   string    `json:"filled"`
	AvgPx    string    `json:"avg_px"`
	Text     string    `json:"text"`
	First    time.Time `json:"first"`
	Last     time.Time `json:"last"`
	Replaced string    `json:"replaced,omitempty"` // ClOrdID this order replaced
}

type orderLog struct {
	mu    sync.Mutex
	rows  map[string]*OrderRow
	order []string // keys, oldest first
}

const orderKeep = 2000

func ordTypeWord(t, tif byte) string {
	var s string
	switch t {
	case '1':
		s = "market"
	case '2':
		s = "limit"
	default:
		s = string(t)
	}
	switch tif {
	case '3':
		s += " IOC"
	case '4':
		s += " FOK"
	case '1':
		s += " GTC"
	case '0':
		if t == '2' {
			s += " day"
		}
	}
	return s
}

func sideWord(b byte) string {
	if b == SideSell {
		return "sell"
	}
	return "buy"
}

// note folds one report into the log and returns the rows that changed.
func (l *orderLog) note(rep ExecReport) []OrderRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.rows == nil {
		l.rows = map[string]*OrderRow{}
	}
	key := rep.Session + "|" + rep.ClOrdID
	var changed []OrderRow
	switch {
	case rep.ExecType == ExecRejected && rep.OrderID == "NONE" && l.rows[key] != nil:
		// A new order refused for reusing a ClOrdID: its own row.
		key += "|dup" + strconv.FormatInt(rep.TransactTime.UnixNano(), 10)
	case rep.ExecType == ExecCanceled && rep.OrigClOrdID != "":
		key = rep.Session + "|" + rep.OrigClOrdID
	case rep.ExecType == ExecReplaced && rep.OrigClOrdID != "":
		if old := l.rows[rep.Session+"|"+rep.OrigClOrdID]; old != nil {
			old.Status, old.Last = "replaced", rep.TransactTime
			old.Text = "replaced by " + rep.ClOrdID
			changed = append(changed, *old)
		}
	}
	row := l.rows[key]
	if row == nil {
		row = &OrderRow{Key: key, Session: rep.Session, ClOrdID: rep.ClOrdID, First: rep.TransactTime}
		l.rows[key] = row
		l.order = append(l.order, key)
		if len(l.order) > orderKeep {
			delete(l.rows, l.order[0])
			l.order = l.order[1:]
		}
	}
	if rep.ExecType == ExecReplaced {
		row.Replaced = rep.OrigClOrdID
	}
	row.Client = rep.OnBehalfOf
	if row.Client == "" {
		row.Client = rep.Account
	}
	if rep.OrderID != "" && rep.OrderID != "NONE" || row.OrderID == "" {
		row.OrderID = rep.OrderID
	}
	row.Symbol, row.Side, row.Type = rep.Symbol, sideWord(rep.Side), ordTypeWord(rep.OrdType, rep.TIF)
	row.Qty, row.Price, row.Filled, row.AvgPx = rep.OrderQty, rep.Price, rep.CumQty, rep.AvgPx
	if rep.Text != "" {
		row.Text = rep.Text
	}
	row.Last = rep.TransactTime
	if rep.ExecType != ExecStatus || row.Status == "" {
		switch rep.OrdStatus {
		case StatusNew:
			row.Status = "working"
		case StatusPartial:
			row.Status = "part filled"
		case StatusFilled:
			row.Status = "filled"
		case StatusCanceled:
			row.Status = "cancelled"
			if f := row.Filled; f != "" && f != "0" {
				row.Status = "part filled, rest cancelled"
			}
		case StatusRejected:
			row.Status = "rejected"
		default:
			row.Status = string(rep.OrdStatus)
		}
	}
	return append(changed, *row)
}

func (l *orderLog) list() []OrderRow {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]OrderRow, 0, len(l.order))
	for i := len(l.order) - 1; i >= 0; i-- {
		out = append(out, *l.rows[l.order[i]])
	}
	return out
}

// Orders returns this node's latest orders, newest first.
func (r *Router) Orders() []OrderRow { return r.orderLog.list() }

// SetOnOrder sets the order-state hook (before Run). It is called from the
// router's goroutine and must not block.
func (r *Router) SetOnOrder(f func(OrderRow)) { r.d.OnOrder = f }

func (r *Router) noteReport(rep ExecReport) {
	for _, row := range r.orderLog.note(rep) {
		if r.d.OnOrder != nil {
			r.d.OnOrder(row)
		}
	}
}
