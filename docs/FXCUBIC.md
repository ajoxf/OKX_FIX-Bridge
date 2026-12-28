# FXCubic integration (FXCubic dialect)

Nexus FIX Bridge offers OKX liquidity to an FXCubic bridge the same way it
offers it to the oneZero Hub: as a FIX liquidity provider. FXCubic connects to
Nexus as a client (initiator) with one price session and one trade session.
Nexus speaks FXCubic's own API (FXCubic FIX API v1.2.2, FIX 4.3) on those
sessions. The oneZero sessions keep running beside them; the OKX side, the
journal, failover and pre-trade risk are shared.

The FXCubic API document and conformance test are FXCubic's; they are not in
this public repository. Symbol configurations that name liquidity providers
stay out of it too.

## How it fits

```
FXCubic bridge ──FIX 4.3──▶ Nexus price session  (V → W / Y)
 (symbol XAUUSD.pp:        Nexus trade session  (D → 8)
  OKX is one source)              │
                                  ├─ pre-trade risk (client = 583 account, limits by 583 group)
                                  ├─ write-ahead journal (JetStream, majority ack)
                                  └─ OKX WebSocket: order op (fill-or-kill), orders push
```

On the FXCubic side, OKX becomes one more source in a symbol's
configuration (provider = the Nexus sessions, symbol id as configured in
Nexus), with its own priority and the symbol's markup. Nexus streams OKX's
book; when FXCubic routes an order to this source it sends a NewOrderSingle;
Nexus answers with execution reports.

## Session setup

| Item | Nexus | FXCubic |
| --- | --- | --- |
| FIX version | FIX.4.3 (`dialect: "fxcubic"`) | same |
| Sessions | one `quote` and one `trade` session with `dialect: "fxcubic"` | price session and trade session |
| CompIDs | `sender_comp_id` = Nexus, `target_comp_id` = FXCubic | the reverse |
| Logon | Username (553) must equal `username`; Password (554) from the vault (`password_ref`); both compared in constant time, password never logged | sends 553 and 554 |
| Sequence numbers | reset at every Logon (`ResetOnLogon`), as FXCubic requires (141=Y) | 141=Y |
| Encryption | 98=0; TLS on the socket (Nexus `fix.tls`) or stunnel | TLS |
| Heartbeat | FXCubic's HeartBtInt (108) | |
| Ports | one per session; the standby node does not listen, so FXCubic's host list fails over | host list with every Nexus node |
| Data dictionary | `spec/FXCUBIC43.xml` (standard FIX 4.3) | |

Config (`configs/bridge.fxcubic.example.json`):

```json
{ "role": "quote", "dialect": "fxcubic", "sender_comp_id": "NEXUS_Q", "target_comp_id": "FXCUBIC_Q", "port": 10538, "username": "[FXCUBIC USERNAME]", "password_ref": "fix/fxcubic_q" },
{ "role": "trade", "dialect": "fxcubic", "sender_comp_id": "NEXUS_T", "target_comp_id": "FXCUBIC_T", "port": 10539, "username": "[FXCUBIC USERNAME]", "password_ref": "fix/fxcubic_t" }
"fxcubic": { "data_dictionary": "spec/FXCUBIC43.xml", "fill_exec_type": "2", "echo_link_id": true, "require_link_id": false, "hold_reports": 100000 }
```

**Connecting with FXCubic's ONEZERO provider (agreed).** FXCubic's LP
setup takes the oneZero format, so FXCubic can instead connect to a pair of
ordinary oneZero-format sessions of its own (FIX 4.4, password only, no
username), configured like the Hub's but with other CompIDs and ports
(`deploy/livetest/bridge.json`: `NEXUS_Q`/`FXCUBIC_Q` on 10538,
`NEXUS_T`/`FXCUBIC_T` on 10539). Behaviour is then the oneZero one
(IOC/FOK/limit, partial fills, cancel/replace), and the sections below on
the FXCubic dialect do not apply. The console's Counterparties page shows
the details to give FXCubic and makes the passwords. FXCubic maps its
instruments to the Nexus symbols on its side.

## Prices

| FXCubic sends | Nexus does |
| --- | --- |
| V, 263=1, one symbol (recommended by FXCubic), 264 depth (1 = top of book) | subscribes; sends a W at once and on every change (throttled, latest value wins) |
| V, 263=2 with the MDReqID to stop | unsubscribes |
| unknown symbol | Y, 281=0 |
| MDReqID already in use | Y, 281=1 |

W carries 262, 55 and for each level 269 (0 bid / 1 offer), 270, 271 (size in
FXCubic's quantity unit) and 290 (level number). When OKX prices go stale
(no update for `market_data.stale_after`), Nexus sends a W with no entries
(268=0) so FXCubic stops using the source (to confirm with FXCubic; see the
open questions).

## Orders

| Tag | FXCubic | Nexus |
| --- | --- | --- |
| 11 ClOrdID | unique per session | duplicate in the day → rejected |
| 583 ClOrdLinkID | `account-ticket-group`, account and ticket numeric | account = client for risk, kill switches and routing; group selects `risk.groups` limits; echoed back in 526 |
| 1 Account | optional | used as the client only if 583 is absent |
| 55 Symbol | e.g. XAUUSD | mapped to the OKX instrument in `instruments` |
| 54 Side | 1 / 2 | buy / sell |
| 38 OrderQty | FXCubic's unit | × `lot_multiplier` = base units (e.g. ounces); for a swap ÷ OKX contract value = contracts, which must be a whole number of OKX lots, else rejected (never rounded) |
| 40 OrdType | 1 market, 2 limit | see below |
| 44 Price | limit price; for market, the worst acceptable price | becomes the fill-or-kill limit |
| 59 TimeInForce | 3 (IOC) only | anything else rejected |
| 21 HandlInst, 60 TransactTime | required by FIX 4.3 | not used |

**All or nothing.** FXCubic's API has no partial-fill or cancelled status,
so every FXCubic order goes to OKX as **fill-or-kill**: OKX fills it in full
or not at all. A limit order uses its price; a market order uses its worst
acceptable price (44). A market order without 44 is rejected: Nexus never
picks a price for a client. If OKX fills the order through several trades,
Nexus reports one complete fill at OKX's average price.

The usual checks apply first: kill switches, price collar against the OKX
mid, max quantity and notional, client limits (per account, else per group,
else defaults), net position, free margin, fresh price, rate limits. A
rejected order never reaches OKX.

## Execution reports

| Case | 150 | 39 | Fields |
| --- | --- | --- | --- |
| OKX accepted | 0 | 0 | 37 OKX ordId, 151 = 38 |
| Filled | `fill_exec_type`: 2 (default) or F | 2 | 32 = 14 = 38, 31 = 6 = OKX average price, 151 = 0, 17 = OKX trade id |
| Not filled (fill-or-kill) | 8 | 8 | 58 OKX's reason, 14 = 0 |
| Rejected by Nexus | 8 | 8 | 58 reason (risk, symbol, size, …), 37 = NONE |

Every report has 11, 17, 37, 54, 55, 38, 44 (if set), 151, 14, 6, 60, and
526 = the order's 583 (`echo_link_id`). No oneZero-only fields (128, 1, 40,
59).

If OKX ever reports a partial fill of a fill-or-kill order (it should not),
Nexus reports it (39=1, then 39=4) and raises an error: a fill is never
hidden.

## Disconnects and failover

FXCubic resets sequence numbers at every Logon, so it cannot ask for missed
reports with a ResendRequest. Nexus therefore:

- **holds** every report for an FXCubic trade session that is down (up to
  `hold_reports`), and sends them right after the next Logon, flagged
  PossResend (97=Y), in order. A full queue raises
  `OKXBridgeHeldReportsDropped`; the report is still in the journal and the
  order trace;
- **on failover** (lease mode), the new active node replays the journal and
  sends, after FXCubic logs on through its host list, every report decided
  since FXCubic's last Logon that is not in the shared FIX store, flagged
  PossResend. Reports from earlier FXCubic sessions are not sent again;
- orders in flight at OKX are resolved by lookup and reconciliation, never
  guessed.

A report written to the socket just before a network cut may still be lost
in transit; FIX 4.3 without resends cannot recover it. FXCubic's own
reconciliation (or the Message Log) is the fallback; see the open questions.

## Open questions for FXCubic

| # | Question | Nexus default |
| --- | --- | --- |
| 1 | ExecType (150) on a fill: 2 (as in their table) or F (as in their LastQty text)? | 2, configurable (`fill_exec_type`) |
| 2 | Should 526 echo 583? | yes (`echo_link_id`) |
| 3 | Stale prices: is an empty W (268=0) the right way to withdraw? | empty W |
| 4 | Do they accept unsolicited execution reports (97=Y) after a reconnect? | sent |
| 5 | Quantity unit per symbol (ounces or lots for XAUUSD)? | `lot_multiplier` per instrument |
| 6 | Will they run the conformance test on XAUUSD and BTCUSD instead of EURUSD and GBPUSD (OKX lists no FX pairs)? | yes, in the tests below |
| 7 | Do market orders always carry 44? | rejected without it |
| 8 | Is 583 always present? | optional (`require_link_id` false) |

## Conformance test

FXCubic's conformance test is automated in
`internal/bridge/fxcubic_test.go`, with okx-fake as OKX and hub-sim playing
FXCubic (FIX 4.3, Username and Password, reset on Logon):

| FXCubic test | Automated as | Checks |
| --- | --- | --- |
| 1 Logon both sessions, heartbeats | every FXCubic test; `TestFXCubicLogonNeedsUsername` | logon with 553/554; a wrong Username is refused |
| 2 Continuous prices (EURUSD, GBPUSD) | `TestFXCubicConformance` (XAUUSD, BTCUSD) | continuous W on both; sizes in ounces |
| 3.1 Four fills, last one a limit | `TestFXCubicConformance` | buy 3, sell 7, buy 11 (market with 44), sell 1 limit: 150=2, 39=2, 32=14=38; one order across two OKX levels is one fill at the average price |
| 3.2 Reject | `TestFXCubicConformance` | fill-or-kill miss, market without 44, GTC, bad 583, unknown symbol, duplicate ClOrdID: 150=8, 39=8, 58 |
| 3.3 Tag 583 | `TestFXCubicConformance`, `TestFXCubicClientAndGroupLimits` | 526 echoes 583; account limits, group limits and client kill switch |
| 4 Abrupt disconnect | `TestFXCubicAbruptDisconnect` | network cut without Logout; reconnect; fill decided while down arrives with 97=Y; prices resubscribed; trading continues |
| (failover) | `TestFXCubicFailover` | active node killed with an order at OKX: standby active in < 5 s, fill sent once after FXCubic logs on via its host list; earlier sessions' reports not resent |

For the live test with FXCubic: run `cmd/live-check` against OKX demo first,
then give FXCubic the price and trade session details, and record the
execution price and filled volume of each test order from the Message Log
or `/api/orders` for their sheet.

## Gold on OKX

XAU-USDT-SWAP is a USDT-margined perpetual priced in USDT, trading around
the clock. Before going live:

- set trading hours for the source in FXCubic (or disable the symbol in
  Nexus out of hours), so OKX is not the only gold price at weekends;
- decide how markup covers the USDT/USD basis;
- the hedge position at OKX pays or receives funding;
- confirm the instrument is available to your OKX entity and domain;
- set FXCubic's quantity step for this source to OKX's contract size, so
  orders are never rejected for an uneven size.
