package console

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateButton(t *testing.T) {
	dir := t.TempDir()
	e := newEnvOpts(t, func(o *Options) { o.UpdateDir = dir })
	_, as := e.onboard("ann", RoleAdmin)
	_, ds := e.onboard("dan", RoleDealer)
	admin, dealer := e.login("ann", as), e.login("dan", ds)

	// Updater not installed yet.
	if _, v := dealer.do("GET", "/api/update", nil); v["enabled"] != true || v["installed"] != false {
		t.Fatalf("before install: %v", v)
	}
	if st, out := admin.do("POST", "/api/update", map[string]string{"reason": "x"}); st != 409 || !strings.Contains(out["error"].(string), "install-updater") {
		t.Fatalf("not installed: %d %v", st, out)
	}
	av := `{"current":{"commit":"aaa","date":"2026-12-29T10:00:00Z","subject":"old"},"available":[{"commit":"bbb","date":"2026-12-29T11:00:00Z","subject":"Fills tab"}],"checked_at":"2026-12-29T12:00:00Z"}`
	if err := os.WriteFile(filepath.Join(dir, "available.json"), []byte(av), 0o644); err != nil {
		t.Fatal(err)
	}
	_, v := dealer.do("GET", "/api/update", nil)
	if v["installed"] != true || len(v["available"].([]any)) != 1 || v["current"].(map[string]any)["commit"] != "aaa" {
		t.Fatalf("view: %v", v)
	}

	if st, _ := dealer.do("POST", "/api/update", map[string]string{"reason": "x"}); st != 403 {
		t.Fatalf("dealer updated: %d", st)
	}
	if st, _ := admin.do("POST", "/api/update", map[string]string{"reason": ""}); st != 400 {
		t.Fatalf("no reason: %d", st)
	}
	e.be.open = 2
	if st, out := admin.do("POST", "/api/update", map[string]string{"reason": "x"}); st != 409 || !strings.Contains(out["error"].(string), "2 orders") {
		t.Fatalf("with working orders: %d %v", st, out)
	}
	e.be.open = 0
	st, out := admin.do("POST", "/api/update", map[string]string{"reason": "new tabs"})
	if st != 200 || out["status"] != "requested" {
		t.Fatalf("update: %d %v", st, out)
	}
	var req updateRequest
	b, err := os.ReadFile(filepath.Join(dir, "update-request"))
	if err != nil || json.Unmarshal(b, &req) != nil || req.By != "ann" || req.ID != out["id"] || req.Reason != "new tabs" {
		t.Fatalf("request file: %s %v", b, err)
	}
	if st, _ := admin.do("POST", "/api/update", map[string]string{"reason": "again"}); st != 409 {
		t.Fatalf("second request while pending: %d", st)
	}
	// The updater picks it up and reports.
	_ = os.Remove(filepath.Join(dir, "update-request"))
	_ = os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"id":"`+req.ID+`","state":"running","by":"ann","message":"building","log":["a","b"]}`), 0o644)
	if _, v := admin.do("GET", "/api/update", nil); v["status"].(map[string]any)["state"] != "running" || v["pending"] != false {
		t.Fatalf("running: %v", v)
	}
	if st, _ := admin.do("POST", "/api/update", map[string]string{"reason": "again"}); st != 409 {
		t.Fatalf("update while running: %d", st)
	}
	if st, _ := admin.do("POST", "/api/update/check", map[string]string{}); st != 200 {
		t.Fatalf("check: %d", st)
	}
	if _, err := os.Stat(filepath.Join(dir, "check-request")); err != nil {
		t.Fatal("no check request")
	}
	if a := e.audits("node.update"); len(a) != 2 || a[0].Outcome != "ok" || a[1].Outcome != "denied" {
		t.Fatalf("audit: %+v", a)
	}
}

func TestUpdateButtonOff(t *testing.T) {
	e := newEnv(t)
	_, as := e.onboard("ann", RoleAdmin)
	admin := e.login("ann", as)
	if _, v := admin.do("GET", "/api/update", nil); v["enabled"] != false {
		t.Fatalf("%v", v)
	}
	if st, _ := admin.do("POST", "/api/update", map[string]string{"reason": "x"}); st != 400 {
		t.Fatalf("%d", st)
	}
}
