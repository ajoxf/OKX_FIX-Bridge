# oneZero UAT conformance checklist

Run against the UAT bridge on OKX demo trading, with hub-sim first and then the
real oneZero UAT Hub.

## Session layer (milestone 1–2)

- [x] Quote and Trade sessions log on with correct CompIDs and password (automated test)
- [x] Wrong password is rejected; session never logs on (automated test)
- [x] Passwords never appear in logs (554 masked)
- [ ] TLS with a valid certificate, Hub validating certificates
- [ ] Heartbeat / TestRequest / ResendRequest / SequenceReset per oneZero spec
- [ ] Reconnect keeps sequence numbers (no reset on logon)
- [ ] Failover to DR host from the Hub's host list

## Market data (milestone 3)

- [x] Subscribe / unsubscribe per symbol; unknown symbol rejected (35=Y) (end-to-end test vs okx-fake)
- [x] Multi-symbol request under one MDReqID
- [x] Stale feed pulls the price within `stale_after`, restored on fresh data (end-to-end test)
- [x] Both OKX connections drop: feeds reconnect, resubscribe, quotes resume (end-to-end test)
- [x] SWAP sizes converted from contracts to base units (end-to-end test)
- [ ] Same checks against real OKX demo (BTC-USDT spot) — needs a host that can reach OKX
- [ ] Confirm with oneZero how a pulled price must be signalled (DEVIATIONS #5)

## Orders (milestones 4–5)

- [x] IOC full fill, partial fill, no fill (Canceled with reason) (end-to-end vs okx-fake)
- [x] FOK kill (end-to-end)
- [x] GTC limit rests (end-to-end); cancel / amend are milestone 5
- [x] Market order (end-to-end)
- [x] SWAP: Hub base units ↔ OKX contracts (end-to-end)
- [x] Rejects: size, price collar, no fresh price, duplicate ClOrdID, OKX sCode (end-to-end)
- [x] Lost ack with pushed fills; lost order → Rejected after the lookup window; lookup errors never guessed (unit + end-to-end)
- [x] Duplicate / out-of-order pushes from several links: LastQty always sums to CumQty (unit)
- [ ] Same suite on OKX demo, then a LIVE test account (`cmd/live-check`, docs/LIVE_TESTING.md)
- [ ] Rejects: expired (expTime) on real OKX
- [ ] Drop copy mirrors every execution report
