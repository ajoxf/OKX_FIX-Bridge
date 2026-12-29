-- +goose Up
-- Each counterparty order's latest state (Orders tab), written by the
-- active node after every report it sends.
CREATE TABLE order_log (
    key         text        PRIMARY KEY,   -- session|ClOrdID (|dup… for a refused reuse)
    session     text        NOT NULL,
    hub_clordid text        NOT NULL,
    order_id    text        NOT NULL DEFAULT '',
    client      text        NOT NULL DEFAULT '',
    symbol      text        NOT NULL DEFAULT '',
    side        text        NOT NULL DEFAULT '',
    ord_type    text        NOT NULL DEFAULT '',
    qty         numeric,
    price       numeric,
    status      text        NOT NULL,
    filled      numeric,
    avg_px      numeric,
    text        text        NOT NULL DEFAULT '',
    replaced    text        NOT NULL DEFAULT '',
    first_at    timestamptz NOT NULL,
    last_at     timestamptz NOT NULL
);
CREATE INDEX order_log_first ON order_log (first_at);

-- +goose Down
DROP TABLE order_log;
