# Local trial with Docker Compose

Everything on one machine: three JetStream nodes, Postgres, two bridge
nodes (bridge-a starts active, bridge-b is the hot standby), okx-fake as
OKX and hub-sim as the oneZero Hub.

```
cp deploy/compose/dev.env.example deploy/compose/dev.env   # edit the CHANGE values
docker compose -f deploy/compose/docker-compose.yml up --build -d
docker compose -f deploy/compose/docker-compose.yml logs -f hub-sim   # prices
curl -s 127.0.0.1:8080/api/ha        # bridge-a
curl -s 127.0.0.1:8081/api/ha        # bridge-b
docker compose -f deploy/compose/docker-compose.yml kill bridge-a     # failover drill
docker compose -f deploy/compose/docker-compose.yml down -v           # remove everything
```

The bridges wait (up to 2 minutes) for the JetStream cluster to form on the
first start. The admin API is published on 127.0.0.1 only: it has no login
yet. This setup is for trials; production is described in
`docs/DEPLOYMENT.md`.
