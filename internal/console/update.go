package console

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The Update button works with the host-side updater
// (deploy/livetest/nexus-updater.sh, run by systemd on the server). They
// share one folder (console.update_dir, mounted into the container):
//
//	available.json      written by the updater: running version and the
//	                    changes waiting on GitHub (it fetches every 10 min)
//	status.json         written by the updater: the last update and its log
//	update-request      written by the console: start an update
//	check-request       written by the console: fetch now
//
// The console never runs anything on the host: it only asks. The updater
// runs a fixed set of commands (git pull --ff-only from the official
// repository, docker compose up --build), whatever the files contain.

// UpdateCommit is one commit as the updater reports it.
type UpdateCommit struct {
	Commit  string `json:"commit"`
	Date    string `json:"date"`
	Subject string `json:"subject"`
}

type updateAvailable struct {
	Current   UpdateCommit   `json:"current"`
	Available []UpdateCommit `json:"available"`
	CheckedAt string         `json:"checked_at"`
	Error     string         `json:"error,omitempty"`
}

type updateStatus struct {
	ID       string   `json:"id"`
	State    string   `json:"state"` // running, done, failed
	By       string   `json:"by"`
	Started  string   `json:"started"`
	Finished string   `json:"finished"`
	From     string   `json:"from"`
	To       string   `json:"to"`
	Message  string   `json:"message"`
	Log      []string `json:"log"`
}

type updateRequest struct {
	ID     string `json:"id"`
	By     string `json:"by"`
	Reason string `json:"reason"`
	At     string `json:"at"`
}

func readJSONFile(path string, v any) bool {
	b, err := os.ReadFile(path)
	if err != nil || len(b) > 1<<20 {
		return false
	}
	return json.Unmarshal(b, v) == nil
}

// writeFileAtomic writes via a temporary file and rename, so the updater
// never reads half a file.
func writeFileAtomic(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (c *Console) updateDir() string { return c.o.UpdateDir }

func (c *Console) updateState() map[string]any {
	dir := c.updateDir()
	out := map[string]any{"enabled": dir != ""}
	if dir == "" {
		return out
	}
	var av updateAvailable
	if !readJSONFile(filepath.Join(dir, "available.json"), &av) {
		out["installed"] = false
		return out
	}
	out["installed"] = true
	if av.Available == nil {
		av.Available = []UpdateCommit{}
	}
	out["current"], out["available"], out["checked_at"], out["check_error"] = av.Current, av.Available, av.CheckedAt, av.Error
	var st updateStatus
	if readJSONFile(filepath.Join(dir, "status.json"), &st) {
		if len(st.Log) > 200 {
			st.Log = st.Log[len(st.Log)-200:]
		}
		out["status"] = st
	}
	_, err := os.Stat(filepath.Join(dir, "update-request"))
	out["pending"] = err == nil
	return out
}

func (c *Console) updateGet(w http.ResponseWriter, _ *http.Request, _ *caller) {
	writeJSON(w, 200, c.updateState())
}

func (c *Console) updateCheck(w http.ResponseWriter, r *http.Request, who *caller) {
	if c.updateDir() == "" {
		fail(w, 400, "Updates from the console are not set up on this server")
		return
	}
	if err := writeFileAtomic(filepath.Join(c.updateDir(), "check-request"), []byte(time.Now().UTC().Format(time.RFC3339))); err != nil {
		fail(w, 500, "The update service could not be reached: "+err.Error())
		return
	}
	writeJSON(w, 200, map[string]string{"status": "checking"})
}

func newUpdateID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return time.Now().UTC().Format("20060102-150405") + "-" + hex.EncodeToString(b)
}

// updateStart asks the updater to update and restart Nexus. Refused while
// orders are working at OKX (as Restart).
func (c *Console) updateStart(w http.ResponseWriter, r *http.Request, who *caller) {
	var in struct {
		Reason string `json:"reason"`
	}
	if err := decode(r, &in); err != nil {
		fail(w, 400, err.Error())
		return
	}
	if strings.TrimSpace(in.Reason) == "" {
		fail(w, 400, "Enter a reason for the change")
		return
	}
	st := c.updateState()
	switch {
	case c.updateDir() == "":
		fail(w, 400, "Updates from the console are not set up on this server")
		return
	case st["installed"] != true:
		fail(w, 409, "The update service is not installed on the server. Please contact technical support (setup: deploy/livetest/install-updater.sh)")
		return
	case st["pending"] == true:
		fail(w, 409, "An update is already starting")
		return
	}
	if s, ok := st["status"].(updateStatus); ok && s.State == "running" {
		fail(w, 409, "An update is already in progress")
		return
	}
	if n := c.o.Backend.OpenOrders(); n > 0 {
		c.audit(r, who, "", "", "node.update", c.o.Node, "denied", map[string]any{"reason": in.Reason, "open_orders": n})
		fail(w, 409, fmt.Sprintf("%d orders are working at OKX. Cancel them first (Monitor > Cancel all orders), then install the update", n))
		return
	}
	req := updateRequest{ID: newUpdateID(), By: who.user.Username, Reason: in.Reason, At: time.Now().UTC().Format(time.RFC3339)}
	b, _ := json.Marshal(req)
	if err := writeFileAtomic(filepath.Join(c.updateDir(), "update-request"), b); err != nil {
		c.audit(r, who, "", "", "node.update", c.o.Node, "failed", map[string]any{"reason": in.Reason, "error": err.Error()})
		fail(w, 500, "The update service could not be reached: "+err.Error())
		return
	}
	var from any
	if cur, ok := st["current"].(UpdateCommit); ok {
		from = cur.Commit
	}
	c.audit(r, who, "", "", "node.update", c.o.Node, "ok", map[string]any{"reason": in.Reason, "id": req.ID, "from": from,
		"changes": len(asCommits(st["available"]))})
	writeJSON(w, 200, map[string]string{"id": req.ID, "status": "requested"})
}

func asCommits(v any) []UpdateCommit {
	c, _ := v.([]UpdateCommit)
	return c
}
