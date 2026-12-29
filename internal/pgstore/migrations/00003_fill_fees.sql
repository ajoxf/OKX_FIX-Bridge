-- +goose Up
-- Maker or taker, and OKX's fee per fill (negative = charged, positive =
-- rebate), from the orders channel or, for missed pushes, /trade/fills.
ALTER TABLE fills ADD COLUMN liquidity text NOT NULL DEFAULT '';
ALTER TABLE fills ADD COLUMN fee numeric;
ALTER TABLE fills ADD COLUMN fee_ccy text NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE fills DROP COLUMN fee_ccy;
ALTER TABLE fills DROP COLUMN fee;
ALTER TABLE fills DROP COLUMN liquidity;
