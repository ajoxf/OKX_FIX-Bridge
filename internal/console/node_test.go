package console

import (
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type setupInfo struct{}

func (setupInfo) Problem() (string, string) { return "account A: code 50111", "check the API key" }

func TestRestartAndSetupMode(t *testing.T) {
	var restarted atomic.Value
	e := newEnvOpts(t, func(o *Options) {
		o.Setup = setupInfo{}
		o.Restart = func(by string) { restarted.Store(by) }
	})
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	st, v := dealer.do("GET", "/api/node", nil)
	if st != 200 || v["setup"] != true || v["hint"] != "check the API key" || !strings.Contains(v["problem"].(string), "50111") || v["can_restart"] != true {
		t.Fatalf("node: %d %v", st, v)
	}
	if st, _ := dealer.do("POST", "/api/node/restart", map[string]string{"reason": "x"}); st != 403 {
		t.Fatalf("dealer restart: %d", st)
	}
	if st, _ := admin.do("POST", "/api/node/restart", map[string]string{}); st != 400 {
		t.Fatalf("restart without a reason: %d", st)
	}
	e.be.mu.Lock()
	e.be.open = 2
	e.be.mu.Unlock()
	if st, out := admin.do("POST", "/api/node/restart", map[string]string{"reason": "x"}); st != 409 || !strings.Contains(out["error"].(string), "2 orders") {
		t.Fatalf("restart with working orders: %d %v", st, out)
	}
	e.be.mu.Lock()
	e.be.open = 0
	e.be.mu.Unlock()
	if st, _ := admin.do("POST", "/api/node/restart", map[string]string{"reason": "key fixed"}); st != 200 {
		t.Fatalf("restart: %d", st)
	}
	for i := 0; i < 50 && restarted.Load() == nil; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if restarted.Load() != "ann" {
		t.Fatalf("restart not called: %v", restarted.Load())
	}
	if len(e.audits("node.restart")) != 2 { // refused + ok
		t.Fatalf("restart audits: %v", e.audits("node.restart"))
	}
}
