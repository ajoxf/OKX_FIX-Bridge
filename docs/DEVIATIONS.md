# Deviations from the oneZero LP FIX spec

Every place the bridge behaves differently from the oneZero spec, or from
standard FIX 4.4, is listed here with a reason. To be reviewed with oneZero
during conformance.

| # | Area | Behaviour | Reason | Status |
| --- | --- | --- | --- | --- |
| 1 | TimeInForce Day (59=0) | Sent to OKX as a GTC limit | OKX has no Day time-in-force | Confirm with oneZero |
| 2 | Off-tick prices / off-lot sizes | Rejected with reason, never rounded | The executed order must equal the Hub's order | Confirm |
| 3 | OKX hedge (long/short) mode | Not supported; sub-accounts must be in net mode | Hub orders carry no open/close intent | Confirm |
| 4 | Margin spot market BUY | Rejected; use limit IOC | OKX reads `sz` as quote currency for these | Confirm |
