package fixserver

import "sync/atomic"

// SymbolMap translates between Hub symbols and a counterparty's names for
// them (FXCubic sessions). It can be changed while sessions run.
type SymbolMap struct {
	v atomic.Pointer[symbolPair]
}

type symbolPair struct {
	toHub, fromHub map[string]string
}

// NewSymbolMap returns a map from Hub symbol to counterparty name.
func NewSymbolMap(hubToName map[string]string) *SymbolMap {
	m := &SymbolMap{}
	m.Set(hubToName)
	return m
}

// Set replaces the names.
func (m *SymbolMap) Set(hubToName map[string]string) {
	p := &symbolPair{toHub: map[string]string{}, fromHub: map[string]string{}}
	for h, n := range hubToName {
		if n == "" || n == h {
			continue
		}
		p.fromHub[h], p.toHub[n] = n, h
	}
	m.v.Store(p)
}

// ToHub returns the Hub symbol for a counterparty's name (the name itself
// when it has no entry).
func (m *SymbolMap) ToHub(name string) string {
	if m == nil {
		return name
	}
	if h, ok := m.v.Load().toHub[name]; ok {
		return h
	}
	return name
}

// FromHub returns the counterparty's name for a Hub symbol.
func (m *SymbolMap) FromHub(hub string) string {
	if m == nil {
		return hub
	}
	if n, ok := m.v.Load().fromHub[hub]; ok {
		return n
	}
	return hub
}
