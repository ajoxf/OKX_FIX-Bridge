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

## Orders (implemented, milestone 4)

NewOrderSingle (D), Trade session only:

| Tag | Use |
| --- | --- |
| 115 OnBehalfOfCompID (header) | Echoed as DeliverToCompID (128) on every report |
| 1 Account | Echoed |
| 11 ClOrdID | Duplicate per session rejected |
| 55 Symbol | Hub symbol → OKX instId |
| 54 Side | 1 buy, 2 sell |
| 38 OrderQty | × `lot_multiplier` = base units; ≤ `max_order_qty`; SWAP: ÷ `ctVal` = contracts (exact) |
| 40 / 59 / 18 | → OKX `ordType` (table above) |
| 44 Price | On the OKX tick or rejected; within `price_collar_pct` of the fresh OKX mid |

OKX request (private WS `order` op): `instId`, `tdMode`, `clOrdId` (bridge
generated, prefix per node), `side`, `ordType`, `sz`, `px`, `tgtCcy`/`ccy`
(spot rules), `expTime` = now + `orders.exp_time`.

ExecutionReport (8):

| Tag | Source |
| --- | --- |
| 37 OrderID | OKX `ordId` (bridge clOrdId until OKX assigns one) |
| 17 ExecID | `N-`/`C-`/`R-` + clOrdId for status events; `T-<clOrdId>-<tradeId>` for fills |
| 150 / 39 | New 0/0, Trade F/1 or F/2, Canceled 4/4, Rejected 8/8 |
| 14 CumQty | OKX `accFillSz` (and distinct fills) → Hub units; never decreases |
| 151 LeavesQty | OrderQty − CumQty; 0 once final |
| 6 AvgPx | OKX `avgPx` |
| 31 / 32 LastPx / LastQty | OKX `fillPx`; LastQty = increase in CumQty, so LastQty values always sum to CumQty |
| 58 Text | OKX `cancelSourceReason` / cancelSource text, or `OKX <sCode>: <sMsg>`, or the bridge's reject reason |

## Messages (planned)

| Hub → bridge | Bridge → OKX | Bridge → Hub |
| --- | --- | --- |
| MarketDataRequest V | public WS subscribe `books5`/`bbo-tbt` | W snapshots; Y reject; empty book when stale |
| NewOrderSingle D | private WS `order` | 8 New / Trade / Canceled / Rejected |
| OrderCancelRequest F | private WS `cancel-order` | 8 Canceled or 9 |
| OrderCancelReplaceRequest G | private WS `amend-order` | 8 Replaced or 9 |
| OrderStatusRequest H | orders channel state, REST lookup fallback | 8 (150=I) |

## Market data (implemented, milestone 3)

MarketDataRequest (V) from the Hub, Quote session only:

| Tag | Use |
| --- | --- |
| 262 MDReqID | Echoed on every W / Y. One request may list several symbols. |
| 263 SubscriptionRequestType | `1` subscribe, `2` unsubscribe (all symbols of the MDReqID), `0` snapshot only (current cached book) |
| 264 MarketDepth | Levels per side, capped at `market_data.depth` (max 5 for books5); 0 = cap |
| 265 MDUpdateType | Only `0` (full refresh) supported; anything else is rejected |
| 146 / 55 | Hub symbols, mapped to OKX instId via `instruments` config |

MarketDataSnapshotFullRefresh (W) to the Hub:

| Tag | Source |
| --- | --- |
| 262, 55 | Request ID, Hub symbol |
| 268 NoMDEntries | Bids then offers, best first; `0` when the price is pulled |
| 269 MDEntryType | `0` bid, `1` offer |
| 270 MDEntryPx | OKX price, formatted to the OKX tick |
| 271 MDEntrySize | OKX size → base units (× `ctVal` for SWAP/FUTURES) ÷ `lot_multiplier` |
| 290 MDEntryPositionNo | 1 = best |

MarketDataRequestReject (Y): 281 = `0` unknown symbol or market data disabled,
`1` duplicate MDReqID for the same symbol, `4` unsupported subscription type,
`7` unsupported update type; 58 carries the reason text.

OKX side: channel `books5` (default) or `bbo-tbt` on `/ws/v5/public`, two
independent connections (feeds A and B) carrying the same subscriptions.
