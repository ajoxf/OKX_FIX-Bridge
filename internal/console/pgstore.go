package console

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PGStore keeps console state in Postgres (tables from migration 00002,
// run by pgstore.Migrate).
type PGStore struct {
	Pool *pgxpool.Pool
}

const userCols = `id, username, role, pw_hash, totp_secret, totp_last_step, must_change, failed, locked_until, disabled, created_at, created_by, last_login`

func scanUser(r pgx.Row) (User, error) {
	var u User
	err := r.Scan(&u.ID, &u.Username, &u.Role, &u.PwHash, &u.TOTPSecret, &u.TOTPLastStep, &u.MustChange, &u.Failed,
		&u.LockedUntil, &u.Disabled, &u.CreatedAt, &u.CreatedBy, &u.LastLogin)
	if errors.Is(err, pgx.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

func (p *PGStore) CreateUser(ctx context.Context, u User) (User, error) {
	row := p.Pool.QueryRow(ctx, `INSERT INTO console_users (username, role, pw_hash, totp_secret, must_change, created_at, created_by)
		VALUES ($1,$2,$3,$4,$5,$6,$7) RETURNING `+userCols,
		u.Username, u.Role, u.PwHash, u.TOTPSecret, u.MustChange, u.CreatedAt, u.CreatedBy)
	out, err := scanUser(row)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return User{}, ErrExists
	}
	return out, err
}

func (p *PGStore) UserByName(ctx context.Context, name string) (User, error) {
	return scanUser(p.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM console_users WHERE username = $1`, name))
}

func (p *PGStore) UserByID(ctx context.Context, id int64) (User, error) {
	return scanUser(p.Pool.QueryRow(ctx, `SELECT `+userCols+` FROM console_users WHERE id = $1`, id))
}

func (p *PGStore) Users(ctx context.Context) ([]User, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+userCols+` FROM console_users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (p *PGStore) UpdateUser(ctx context.Context, u User) error {
	t, err := p.Pool.Exec(ctx, `UPDATE console_users SET role=$2, pw_hash=$3, totp_secret=$4, totp_last_step=$5, must_change=$6,
		failed=$7, locked_until=$8, disabled=$9, last_login=$10 WHERE id=$1`,
		u.ID, u.Role, u.PwHash, u.TOTPSecret, u.TOTPLastStep, u.MustChange, u.Failed, u.LockedUntil, u.Disabled, u.LastLogin)
	if err == nil && t.RowsAffected() == 0 {
		return ErrNotFound
	}
	return err
}

func (p *PGStore) CountAdmins(ctx context.Context) (int, error) {
	var n int
	err := p.Pool.QueryRow(ctx, `SELECT count(*) FROM console_users WHERE role = 'admin' AND NOT disabled`).Scan(&n)
	return n, err
}

func (p *PGStore) CreateSession(ctx context.Context, s Session) error {
	_, err := p.Pool.Exec(ctx, `INSERT INTO console_sessions (token_hash, user_id, csrf, setup_only, created_at, last_seen, expires_at, ip)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, s.TokenHash, s.UserID, s.CSRF, s.SetupOnly, s.CreatedAt, s.LastSeen, s.ExpiresAt, s.IP)
	return err
}

func (p *PGStore) SessionByHash(ctx context.Context, h []byte) (Session, error) {
	var s Session
	err := p.Pool.QueryRow(ctx, `SELECT token_hash, user_id, csrf, setup_only, created_at, last_seen, expires_at, ip
		FROM console_sessions WHERE token_hash = $1`, h).
		Scan(&s.TokenHash, &s.UserID, &s.CSRF, &s.SetupOnly, &s.CreatedAt, &s.LastSeen, &s.ExpiresAt, &s.IP)
	if errors.Is(err, pgx.ErrNoRows) {
		return Session{}, ErrNotFound
	}
	return s, err
}

func (p *PGStore) TouchSession(ctx context.Context, h []byte, at time.Time) error {
	_, err := p.Pool.Exec(ctx, `UPDATE console_sessions SET last_seen = $2 WHERE token_hash = $1`, h, at)
	return err
}

func (p *PGStore) DeleteSession(ctx context.Context, h []byte) error {
	_, err := p.Pool.Exec(ctx, `DELETE FROM console_sessions WHERE token_hash = $1`, h)
	return err
}

func (p *PGStore) DeleteUserSessions(ctx context.Context, id int64) error {
	_, err := p.Pool.Exec(ctx, `DELETE FROM console_sessions WHERE user_id = $1`, id)
	return err
}

func (p *PGStore) DeleteExpiredSessions(ctx context.Context, now time.Time) error {
	_, err := p.Pool.Exec(ctx, `DELETE FROM console_sessions WHERE expires_at <= $1`, now)
	return err
}

func (p *PGStore) AppendAudit(ctx context.Context, e AuditEntry) error {
	var details any
	if len(e.Details) > 0 {
		details = e.Details
	}
	_, err := p.Pool.Exec(ctx, `INSERT INTO console_audit (at, username, role, action, target, outcome, details, ip, node)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9)`, e.At, e.Username, e.Role, e.Action, e.Target, e.Outcome, details, e.IP, e.Node)
	return err
}

func (p *PGStore) Audit(ctx context.Context, before int64, limit int) ([]AuditEntry, error) {
	q := `SELECT id, at, username, role, action, target, outcome, details, ip, node FROM console_audit`
	args := []any{limit}
	if before > 0 {
		q += ` WHERE id < $2`
		args = append(args, before)
	}
	rows, err := p.Pool.Query(ctx, q+` ORDER BY id DESC LIMIT $1`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var e AuditEntry
		var d []byte
		if err := rows.Scan(&e.ID, &e.At, &e.Username, &e.Role, &e.Action, &e.Target, &e.Outcome, &d, &e.IP, &e.Node); err != nil {
			return nil, err
		}
		e.Details = d
		out = append(out, e)
	}
	return out, rows.Err()
}

const changeCols = `id, kind, target, payload, base_version, status, requested_by, requested_at, reason, decided_by, decided_at, note`

func scanChange(r pgx.Row) (Change, error) {
	var c Change
	var payload []byte
	err := r.Scan(&c.ID, &c.Kind, &c.Target, &payload, &c.BaseVersion, &c.Status, &c.RequestedBy, &c.RequestedAt, &c.Reason,
		&c.DecidedBy, &c.DecidedAt, &c.Note)
	if errors.Is(err, pgx.ErrNoRows) {
		return Change{}, ErrNotFound
	}
	c.Payload = payload
	return c, err
}

func (p *PGStore) CreateChange(ctx context.Context, c Change) (Change, error) {
	return scanChange(p.Pool.QueryRow(ctx, `INSERT INTO console_changes (kind, target, payload, base_version, status, requested_by, requested_at, reason)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8) RETURNING `+changeCols,
		c.Kind, c.Target, []byte(c.Payload), c.BaseVersion, c.Status, c.RequestedBy, c.RequestedAt, c.Reason))
}

func (p *PGStore) Change(ctx context.Context, id int64) (Change, error) {
	return scanChange(p.Pool.QueryRow(ctx, `SELECT `+changeCols+` FROM console_changes WHERE id = $1`, id))
}

func (p *PGStore) Changes(ctx context.Context, status string, limit int) ([]Change, error) {
	rows, err := p.Pool.Query(ctx, `SELECT `+changeCols+` FROM console_changes WHERE ($1 = '' OR status = $1) ORDER BY id DESC LIMIT $2`, status, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		c, err := scanChange(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func (p *PGStore) DecideChange(ctx context.Context, id int64, status, by, note string, at time.Time) error {
	t, err := p.Pool.Exec(ctx, `UPDATE console_changes SET status=$2, decided_by=$3, note=$4, decided_at=$5 WHERE id=$1 AND status='pending'`,
		id, status, by, note, at)
	if err != nil {
		return err
	}
	if t.RowsAffected() == 0 {
		if _, err := p.Change(ctx, id); err != nil {
			return err
		}
		return ErrConflict
	}
	return nil
}

func (p *PGStore) Overlay(ctx context.Context, name string) (Overlay, error) {
	o := Overlay{Name: name}
	var doc []byte
	err := p.Pool.QueryRow(ctx, `SELECT doc, version, updated_at, updated_by FROM console_overlays WHERE name = $1`, name).
		Scan(&doc, &o.Version, &o.UpdatedAt, &o.UpdatedBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return o, nil
	}
	o.Doc = doc
	return o, err
}

func (p *PGStore) PutOverlay(ctx context.Context, name string, doc json.RawMessage, base int64, by string, at time.Time) (Overlay, error) {
	var t pgconn.CommandTag
	var err error
	if base == 0 {
		t, err = p.Pool.Exec(ctx, `INSERT INTO console_overlays (name, doc, version, updated_at, updated_by) VALUES ($1,$2,1,$3,$4)
			ON CONFLICT (name) DO NOTHING`, name, []byte(doc), at, by)
	} else {
		t, err = p.Pool.Exec(ctx, `UPDATE console_overlays SET doc=$2, version=version+1, updated_at=$3, updated_by=$4
			WHERE name=$1 AND version=$5`, name, []byte(doc), at, by, base)
	}
	if err != nil {
		return Overlay{}, err
	}
	if t.RowsAffected() == 0 {
		return Overlay{}, ErrConflict
	}
	return Overlay{Name: name, Doc: doc, Version: base + 1, UpdatedAt: at, UpdatedBy: by}, nil
}
