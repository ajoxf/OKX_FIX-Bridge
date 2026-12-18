-- +goose Up
-- Queryable copy of the journal (the journal on JetStream is the source of
-- truth). Every table is written idempotently, keyed on natural IDs.

CREATE TABLE order_requests (
    okx_clordid   text PRIMARY KEY,
    session       text        NOT NULL,
    hub_clordid   text        NOT NULL,
    on_behalf_of  text        NOT NULL DEFAULT '',
    account       text        NOT NULL DEFAULT '',
    symbol        text        NOT NULL,
    side          text        NOT NULL,
    ord_type      text        NOT NULL,
    tif           text        NOT NULL DEFAULT '',
    qty           numeric     NOT NULL,
    price         numeric,
    base_qty      numeric     NOT NULL,
    okx_ord_type  text        NOT NULL,
    sent_at       timestamptz NOT NULL,
    node          text        NOT NULL,
    journal_seq   bigint      NOT NULL
);
CREATE INDEX order_requests_hub ON order_requests (session, hub_clordid);

CREATE TABLE execution_reports (
    session       text        NOT NULL,
    exec_id       text        NOT NULL,
    hub_clordid   text        NOT NULL,
    orig_clordid  text        NOT NULL DEFAULT '',
    order_id      text        NOT NULL,
    exec_type     text        NOT NULL,
    ord_status    text        NOT NULL,
    symbol        text        NOT NULL,
    side          text        NOT NULL DEFAULT '',
    order_qty     numeric,
    price         numeric,
    cum_qty       numeric,
    leaves_qty    numeric,
    avg_px        numeric,
    last_px       numeric,
    last_qty      numeric,
    text          text        NOT NULL DEFAULT '',
    on_behalf_of  text        NOT NULL DEFAULT '',
    account       text        NOT NULL DEFAULT '',
    poss_resend   boolean     NOT NULL DEFAULT false,
    transact_time timestamptz NOT NULL,
    journal_seq   bigint      NOT NULL,
    PRIMARY KEY (session, exec_id)
);
CREATE INDEX execution_reports_clordid ON execution_reports (session, hub_clordid);

-- One row per OKX trade: tradeId is unique per instrument.
CREATE TABLE fills (
    inst_id      text        NOT NULL,
    trade_id     text        NOT NULL,
    okx_clordid  text        NOT NULL DEFAULT '',
    okx_ord_id   text        NOT NULL DEFAULT '',
    account      text        NOT NULL DEFAULT '',
    side         text        NOT NULL DEFAULT '',
    fill_px      numeric     NOT NULL,
    fill_sz      numeric     NOT NULL,
    fill_time    timestamptz,
    unexplained  boolean     NOT NULL DEFAULT false,
    journal_seq  bigint      NOT NULL,
    PRIMARY KEY (inst_id, trade_id)
);

CREATE TABLE cancel_rejects (
    session       text        NOT NULL,
    hub_clordid   text        NOT NULL,
    orig_clordid  text        NOT NULL,
    order_id      text        NOT NULL,
    ord_status    text        NOT NULL,
    response_to   text        NOT NULL,
    reason        int         NOT NULL,
    text          text        NOT NULL DEFAULT '',
    transact_time timestamptz NOT NULL,
    journal_seq   bigint      NOT NULL,
    PRIMARY KEY (session, hub_clordid)
);

CREATE TABLE projector_position (
    name        text PRIMARY KEY,
    journal_seq bigint NOT NULL
);

-- +goose Down
DROP TABLE projector_position;
DROP TABLE cancel_rejects;
DROP TABLE fills;
DROP TABLE execution_reports;
DROP TABLE order_requests;
