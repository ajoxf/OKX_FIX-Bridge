# Live-test kit: one server, a live OKX account, hard caps

Runs Nexus FIX Bridge and its Postgres on one Linux server with Docker, on a
**live OKX sub-account** (real funds) in live-test mode, with the operations
console over HTTPS and the FXCubic sessions. The step-by-step guide for the
technical team is the "Starting Nexus on a live OKX account" document.

**Guided setup (no Linux knowledge needed).** On a fresh Ubuntu server, paste:

```sh
git clone https://github.com/ajoxf/OKX_FIX-Bridge.git && bash OKX_FIX-Bridge/deploy/livetest/setup.sh
```

`setup.sh` asks demo or live and the console's web name, then installs
Docker, gets the console certificate (Let's Encrypt, or self-signed if port
80 is closed), writes `live.env` (made-up values for the console key,
database and FIX passwords, kept on every later run), sets `bridge.json` for
demo or live, starts Nexus and creates the first admin login. Run it again
at any time, e.g. to switch from demo to live. To install a newer Nexus
afterwards: `git stash && git pull && git stash pop`, then run it again.

**The OKX key is kept in AWS Secrets Manager**, typed in on the AWS website,
never in a file on the server (`secrets.provider: aws` with `env_fallback`:
the database address and console key stay in `live.env`, FIX passwords come
from AWS or else `live.env`). Once, on the AWS website: an IAM role for the
server (policy printed by `setup.sh`: read `nexus/livetest/*`, write
`nexus/livetest/fix/*`), attached to the instance, and the instance's
metadata hop limit set to 2 (the container needs the extra hop). Then a
secret named `nexus/livetest/okx/live-test` with three key/value rows
`api_key`, `secret_key`, `passphrase`.

**If Nexus cannot start trading** (key refused, secret missing, wrong
position mode, ...) it no longer stops: it runs only the console, in setup
mode. Every page says "Nexus is not trading" and why, in plain words;
Exchanges shows the secret's exact name and a Test button; **Retry now**
starts Nexus again (it also retries every 5 minutes). Nothing trades and no
FIX port is open meanwhile. Admins also get **Restart** on the Monitor
(refused while orders are working); Docker's restart policy starts Nexus
again.

The manual version:

```sh
cd deploy/livetest
cp live.env.example live.env && chmod 600 live.env   # fill in every CHANGE
mkdir -p tls && cp /path/console.crt /path/console.key tls/
# edit bridge.json if needed: CompIDs, caps (FXCubic's passwords can be
# made later in the console: FIX Connections)
docker compose up --build -d
docker compose exec bridge nexus-fix-bridge -config /etc/nexus/bridge.json -create-user <name> -role admin
docker compose exec bridge live-check -symbol BTC-USDT -qty 0.0001        # no-fill checks
docker compose exec bridge live-check -symbol BTC-USDT -qty 0.0001 -fill  # one tiny round trip
```

Safety caps in `bridge.json` (all enforced before an order reaches OKX):

| Guard | Value in the kit |
| --- | --- |
| Start needs `BRIDGE_CONFIRM_LIVE_FUNDS=yes` in `live.env` | off (`no`) |
| Markets offered | every OKX spot, swap and futures market, by its OKX name (`okx_markets`) |
| Markets allowed to trade | those switched on (Symbols tab, or `risk.markets`): BTC-USDT |
| Value per order (`live_test.max_order_notional`) | 100 USDT |
| Size per order (`max_order_qty`) | 0.001 BTC |
| Net position per symbol (`max_net_position`) | 0.005 BTC, **including BTC already in the sub-account** |
| Price collar vs OKX mid | 0.5% |
| Client limits | 500 USDT per order, 2,000 USDT per minute, 20 orders per second |
| Every other market | prices only, until trading is switched on |

Keep only USDT in the test sub-account: BTC already held counts towards the
net position limit and blocks buys.

Secrets sit in `live.env` on the server (env provider; allowed outside
production). Production uses AWS Secrets Manager: docs/OPERATIONS.md.

## Updates (Update button)

Install the updater once, on the server:

```
cd ~/OKX_FIX-Bridge && git pull
sudo bash deploy/livetest/install-updater.sh
cd deploy/livetest && sudo docker compose up -d
```

From then on Monitor shows the running version and how many updates are
waiting (checked every 10 minutes). An admin clicks **Update…**, reads the
list of changes, gives a reason and confirms: the new version is built while
Nexus keeps running, then Nexus restarts (about 30 seconds; FXCubic and the
price feeds reconnect by themselves). Refused while orders are working.
Recorded in the audit log.

If `bridge.json` was edited on the server, the edited copy is kept in
`control/bridge.json.before-<id>` and the repository's version is used. Any
other file edited by hand stops the update (nothing changes).

On the server the `nexus` command does the same: `nexus status`,
`nexus logs [10m]`, `nexus check`, `nexus update`, `nexus restart`.
