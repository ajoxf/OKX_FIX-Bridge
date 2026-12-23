-- +goose Up
-- Operations console: users, login sessions, audit log, change requests
-- (approvals) and settings overlays edited from the console.

CREATE TABLE console_users (
    id             bigserial   PRIMARY KEY,
    username       text        NOT NULL UNIQUE,
    role           text        NOT NULL,
    pw_hash        text        NOT NULL,
    totp_secret    text        NOT NULL DEFAULT '', -- sealed (AES-GCM), '' = not enrolled
    totp_last_step bigint      NOT NULL DEFAULT 0,
    must_change    boolean     NOT NULL DEFAULT true,
    failed         integer     NOT NULL DEFAULT 0,
    locked_until   timestamptz,
    disabled       boolean     NOT NULL DEFAULT false,
    created_at     timestamptz NOT NULL DEFAULT now(),
    created_by     text        NOT NULL DEFAULT '',
    last_login     timestamptz
);

CREATE TABLE console_sessions (
    token_hash  bytea       PRIMARY KEY, -- sha256 of the cookie value
    user_id     bigint      NOT NULL REFERENCES console_users (id) ON DELETE CASCADE,
    csrf        text        NOT NULL,
    setup_only  boolean     NOT NULL DEFAULT false,
    created_at  timestamptz NOT NULL,
    last_seen   timestamptz NOT NULL,
    expires_at  timestamptz NOT NULL,
    ip          text        NOT NULL DEFAULT ''
);
CREATE INDEX console_sessions_user ON console_sessions (user_id);

-- Append-only: the application never updates or deletes rows.
CREATE TABLE console_audit (
    id        bigserial   PRIMARY KEY,
    at        timestamptz NOT NULL,
    username  text        NOT NULL,
    role      text        NOT NULL DEFAULT '',
    action    text        NOT NULL,
    target    text        NOT NULL DEFAULT '',
    outcome   text        NOT NULL,
    details   jsonb,
    ip        text        NOT NULL DEFAULT '',
    node      text        NOT NULL DEFAULT ''
);
CREATE INDEX console_audit_at ON console_audit (at DESC);

CREATE TABLE console_changes (
    id            bigserial   PRIMARY KEY,
    kind          text        NOT NULL,
    target        text        NOT NULL DEFAULT '',
    payload       jsonb       NOT NULL,
    base_version  bigint      NOT NULL DEFAULT 0,
    status        text        NOT NULL, -- pending, applied, rejected, failed
    requested_by  text        NOT NULL,
    requested_at  timestamptz NOT NULL,
    reason        text        NOT NULL DEFAULT '',
    decided_by    text        NOT NULL DEFAULT '',
    decided_at    timestamptz,
    note          text        NOT NULL DEFAULT ''
);
CREATE INDEX console_changes_status ON console_changes (status, requested_at DESC);

CREATE TABLE console_overlays (
    name        text        PRIMARY KEY, -- 'risk', 'accounts'
    doc         jsonb       NOT NULL,
    version     bigint      NOT NULL,
    updated_at  timestamptz NOT NULL,
    updated_by  text        NOT NULL
);

-- +goose Down
DROP TABLE console_overlays;
DROP TABLE console_changes;
DROP TABLE console_audit;
DROP TABLE console_sessions;
DROP TABLE console_users;
