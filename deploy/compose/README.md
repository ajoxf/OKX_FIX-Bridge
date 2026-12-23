# Local trial with Docker Compose

Everything on one machine: three JetStream nodes, Postgres, two bridge
nodes (bridge-a starts active, bridge-b is the hot standby), okx-fake as
OKX and hub-sim as the oneZero Hub.

```
cp deploy/compose/dev.env.example deploy/compose/dev.env   # edit the CHANGE values
docker compose -f deploy/compose/docker-compose.yml up --build -d
docker compose -f deploy/compose/docker-compose.yml logs -f hub-sim   # prices
curl -s 127.0.0.1:8080/api/ha        # bridge-a (dev-only API, no login)
curl -s 127.0.0.1:8081/api/ha        # bridge-b
# console: first admin user (prints a one-time password)
docker compose -f deploy/compose/docker-compose.yml exec bridge-a \
  nexus-fix-bridge -config /etc/nexus/bridge.json -create-user admin -role admin
# then open http://127.0.0.1:8443 (bridge-a) or http://127.0.0.1:8444 (bridge-b)
docker compose -f deploy/compose/docker-compose.yml kill bridge-a     # failover drill
docker compose -f deploy/compose/docker-compose.yml down -v           # remove everything
```

The bridges wait (up to 2 minutes) for the JetStream cluster to form on the
first start. Both bridges share the console's users, audit log and settings
through Postgres. Here the console runs without TLS and the dev-only admin
API (no login) is published on 127.0.0.1; production serves the console over
HTTPS and the admin port only answers health, metrics and profiling. This
setup is for trials; production is described in `docs/OPERATIONS.md`.
