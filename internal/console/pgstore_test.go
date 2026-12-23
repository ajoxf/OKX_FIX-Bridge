package console

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/ajoxf/OKX_FIX-Bridge/internal/pgstore"
)

func pgTestStore(t *testing.T) *PGStore {
	t.Helper()
	dsn := os.Getenv("OKXBRIDGE_TEST_PG_DSN")
	if dsn == "" {
		t.Skip("OKXBRIDGE_TEST_PG_DSN not set")
	}
	ctx := context.Background()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("c%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	cfg, _ := pgxpool.ParseConfig(dsn)
	cfg.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := pgstore.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return &PGStore{Pool: pool}
}

// The same behaviour is required of MemStore and PGStore.
func TestStores(t *testing.T) {
	for name, mk := range map[string]func(*testing.T) Store{
		"mem": func(*testing.T) Store { return NewMemStore() },
		"pg":  func(t *testing.T) Store { return pgTestStore(t) },
	} {
		t.Run(name, func(t *testing.T) { storeContract(t, mk(t)) })
	}
}

func storeContract(t *testing.T, st Store) {
	ctx := context.Background()
	now := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	u, err := st.CreateUser(ctx, User{Username: "ann", Role: RoleAdmin, PwHash: "h", MustChange: true, CreatedAt: now, CreatedBy: "cli"})
	if err != nil || u.ID == 0 {
		t.Fatalf("create: %+v %v", u, err)
	}
	if _, err := st.CreateUser(ctx, User{Username: "ann", Role: RoleViewer, PwHash: "h", CreatedAt: now}); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate: %v", err)
	}
	lock := now.Add(time.Hour)
	u.TOTPSecret, u.TOTPLastStep, u.Failed, u.LockedUntil, u.MustChange = "v1:x", 42, 3, &lock, false
	if err := st.UpdateUser(ctx, u); err != nil {
		t.Fatal(err)
	}
	got, err := st.UserByName(ctx, "ann")
	if err != nil || got.TOTPLastStep != 42 || got.Failed != 3 || got.LockedUntil == nil || !got.LockedUntil.Equal(lock) || got.MustChange {
		t.Fatalf("read back: %+v %v", got, err)
	}
	if _, err := st.UserByName(ctx, "nobody"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing user: %v", err)
	}
	if n, _ := st.CountAdmins(ctx); n != 1 {
		t.Fatalf("admins %d", n)
	}

	s := Session{TokenHash: hashToken("tok"), UserID: u.ID, CSRF: "c", CreatedAt: now, LastSeen: now, ExpiresAt: now.Add(time.Hour), IP: "1.2.3.4"}
	if err := st.CreateSession(ctx, s); err != nil {
		t.Fatal(err)
	}
	if err := st.TouchSession(ctx, s.TokenHash, now.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	gs, err := st.SessionByHash(ctx, s.TokenHash)
	if err != nil || !gs.LastSeen.Equal(now.Add(time.Minute)) || gs.CSRF != "c" {
		t.Fatalf("session: %+v %v", gs, err)
	}
	_ = st.DeleteExpiredSessions(ctx, now.Add(2*time.Hour))
	if _, err := st.SessionByHash(ctx, s.TokenHash); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expired session kept: %v", err)
	}

	for i := 0; i < 3; i++ {
		if err := st.AppendAudit(ctx, AuditEntry{At: now, Username: "ann", Action: fmt.Sprintf("a%d", i), Outcome: "ok", Details: json.RawMessage(`{"x":1}`)}); err != nil {
			t.Fatal(err)
		}
	}
	as, _ := st.Audit(ctx, 0, 2)
	if len(as) != 2 || as[0].Action != "a2" {
		t.Fatalf("audit: %+v", as)
	}
	older, _ := st.Audit(ctx, as[1].ID, 10)
	if len(older) != 1 || older[0].Action != "a0" {
		t.Fatalf("audit page: %+v", older)
	}

	ch, err := st.CreateChange(ctx, Change{Kind: "risk", Target: "limits", Payload: json.RawMessage(`{"a":1}`), Status: ChangePending, RequestedBy: "ann", RequestedAt: now})
	if err != nil || ch.ID == 0 {
		t.Fatalf("change: %v", err)
	}
	if err := st.DecideChange(ctx, ch.ID, ChangeApplied, "bob", "fine", now); err != nil {
		t.Fatal(err)
	}
	if err := st.DecideChange(ctx, ch.ID, ChangeRejected, "bob", "", now); !errors.Is(err, ErrConflict) {
		t.Fatalf("decided twice: %v", err)
	}
	if cs, _ := st.Changes(ctx, ChangeApplied, 10); len(cs) != 1 || cs[0].DecidedBy != "bob" {
		t.Fatalf("changes: %+v", cs)
	}

	o, _ := st.Overlay(ctx, OverlayRisk)
	if o.Version != 0 {
		t.Fatalf("empty overlay version %d", o.Version)
	}
	if _, err := st.PutOverlay(ctx, OverlayRisk, json.RawMessage(`{"v":1}`), 0, "ann", now); err != nil {
		t.Fatal(err)
	}
	if _, err := st.PutOverlay(ctx, OverlayRisk, json.RawMessage(`{"v":2}`), 0, "bob", now); !errors.Is(err, ErrConflict) {
		t.Fatalf("stale put: %v", err)
	}
	if _, err := st.PutOverlay(ctx, OverlayRisk, json.RawMessage(`{"v":2}`), 1, "bob", now); err != nil {
		t.Fatal(err)
	}
	o, _ = st.Overlay(ctx, OverlayRisk)
	if o.Version != 2 || string(o.Doc) != `{"v": 2}` && string(o.Doc) != `{"v":2}` {
		t.Fatalf("overlay: %+v %s", o, o.Doc)
	}
}
