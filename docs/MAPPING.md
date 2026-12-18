# FIX ↔ OKX field mapping

Status: draft. Filled in milestone by milestone; the oneZero LP FIX spec is
authoritative where it differs.

## Units

| Concept | FIX (Hub) | OKX | Conversion (`internal/okx`) |
| --- | --- | --- | --- |
| Quantity | OrderQty (38), base units × instrument `lot_multiplier` | `sz`: base units (SPOT), contracts (SWAP/FUTURES) | `InstrumentSpec.BaseToSz` (exact, never rounds; rejects off-lot) |
| Fill quantity | LastQty (32), CumQty (14) | `fillSz`, `accFillSz` | `InstrumentSpec.SzToBase` |
| Price | Price (44), LastPx (31), AvgPx (6) | `px`, `fillPx`, `avgPx` | `InstrumentSpec.CheckPrice` (on tick or rejected) |
| Client order ID | ClOrdID (11), any string | `clOrdId`, ≤32 alphanumerics | `ClOrdIDGen`; journaled map ClOrdID ↔ clOrdId ↔ ordId |
| Execution ID | ExecID (17) | `tradeId` | unique key; dedupe |

## Order type (`okx.MapOrdType`)

| OrdType (40) | TimeInForce (59) | ExecInst (18) | OKX `ordType` |
| --- | --- | --- | --- |
| 2 Limit | 3 IOC | – | `ioc` |
| 2 Limit | 4 FOK | – | `fok` |
| 2 Limit | 1 GTC / 0 Day / absent | – | `limit` (Day → GTC, see DEVIATIONS) |
| 2 Limit | 1 GTC / 0 Day / absent | 6 | `post_only` |
| 1 Market | any of 0,1,3,4 | – | `market` (spot cash: `tgtCcy=base_ccy`) |
| other | other | – | rejected: unsupported |

## Messages (planned)

| Hub → bridge | Bridge → OKX | Bridge → Hub |
| --- | --- | --- |
| MarketDataRequest V | public WS subscribe `books5`/`bbo-tbt` | W snapshots; Y reject; empty book when stale |
| NewOrderSingle D | private WS `order` | 8 New / Trade / Canceled / Rejected |
| OrderCancelRequest F | private WS `cancel-order` | 8 Canceled or 9 |
| OrderCancelReplaceRequest G | private WS `amend-order` | 8 Replaced or 9 |
| OrderStatusRequest H | orders channel state, REST lookup fallback | 8 (150=I) |
