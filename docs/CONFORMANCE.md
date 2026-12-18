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

- [ ] Subscribe / unsubscribe per symbol; unknown symbol rejected (35=Y)
- [ ] Stale feed pulls the price within 2 s

## Orders (milestones 4–5)

- [ ] IOC full fill, partial fill, no fill (Canceled with reason)
- [ ] FOK fill / kill
- [ ] GTC limit rest, cancel, amend
- [ ] Rejects: size, price collar, balance, expired (expTime)
- [ ] No ack from OKX → resolved by clOrdId lookup, never guessed
- [ ] Drop copy mirrors every execution report
