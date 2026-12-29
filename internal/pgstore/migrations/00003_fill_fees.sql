-- +goose Up
-- Maker or taker, and OKX's fee per fill (negative = charged, positive =
-- rebate), from the orders channel or, for missed pushes, /trade/fills;
-- and the counterparty's view of the fill (symbol, ClOrdID, client, FIX
-- quantity) when Nexus writes the fill itself (no journal).
ALTER TABLE fills ADD COLUMN liquidity text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN fee numeric;
ALTER TABLE fills ADD COLUMN fee_ccy text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN symbol text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN hub_clordid text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN client text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN session text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN fix_qty numeric;
CREATE INDEX fills_time ON fills (fill_time);

-- +goose Down
DROP INDEX fills_time;
ALTER TABLE fills DROP COLUMN fix_qty;
ALTER TABLE fills DROP COLUMN session;
ALTER TABLE fills DROP COLUMN client;
ALTER TABLE fills DROP COLUMN hub_clordid;
ALTER TABLE fills DROP COLUMN symbol;
ALTER TABLE fills DROP COLUMN fee_ccy;
ALTER TABLE fills DROP COLUMN fee;
ALTER TABLE fills DROP COLUMN liquidity;
