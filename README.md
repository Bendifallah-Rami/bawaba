# Bawaba

[![CI](https://github.com/Bendifallah-Rami/bawaba/actions/workflows/ci.yml/badge.svg)](https://github.com/Bendifallah-Rami/bawaba/actions/workflows/ci.yml)

A multi-tenant AI gateway in Go. Applications call one OpenAI-compatible API, and Bawaba takes care of API keys, budgets, rate limits, caching, provider failures and usage tracking.

*Bawaba* (بوابة) means "gate" in Arabic.

```mermaid
flowchart LR
    A[Chatbot] --> G
    B[Translator] --> G
    C[Email tool] --> G
    G[Bawaba] --> M1[AI provider]
    G -. if it fails .-> M2[Backup provider]
    G --- R[(Redis: budgets, rate limits, cache)]
    G --- P[(PostgreSQL: keys, prices, usage)]
```

## What it does

- **Streaming proxy.** Words reach the client as the model writes them. If the client leaves, the call to the model stops too.
- **Budgets that hold under load.** Each tenant has a monthly limit. Parallel requests cannot spend the same money twice.
- **Automatic switch.** If a model fails before its first word, the next one answers. A circuit breaker stops calling a model that keeps failing.
- **Usage and cost.** Every answered request is saved with its tokens and cost, also when the client leaves early.
- **Cache per tenant.** Identical requests with `temperature: 0` are paid once, even if they arrive at the same moment.
- **Rate limits** per API key, and keys stored only as a hash.
- **Admin API and dashboard** for usage, budgets and keys.
- **Prometheus metrics** and Go profiles on a private port.

## See it work

Real output from the included fake models. The route `smart` tries `fake` first, then `fake-backup`:

```console
$ bash docs/ask.sh smart
[fake] Hello! I am a fake model and I always say this.
HTTP 200

$ docker compose stop fakemodel

$ bash docs/ask.sh smart
[fake-backup] Hello! I am a fake model and I always say this.
HTTP 200
```

Both answers are billed, each with the price of the model that answered:

```
    name     | input_tokens | output_tokens |    cost_usd    
-------------+--------------+---------------+----------------
 fake        |            2 |            11 | 0.000013800000
 fake-backup |            2 |            11 | 0.000027600000
```

## Dashboard

Spending per day, tenant and model, plus budgets and API keys. It is part of the gateway program: plain HTML and JavaScript, no build step. It exists only if `ADMIN_TOKEN` is set.

![Dashboard with sample data](docs/dashboard.png)

*Sample data.*

## Try it

You need Docker. No AI account is needed.

```bash
docker compose up --build --detach
docker compose exec gateway createkey -tenant demo   # shows the key once
export BAWABA_KEY=bwb_...
bash docs/ask.sh smart
```

The dashboard is at http://localhost:8080/admin/, with the token `local-only-admin-token`.

Any OpenAI client works too: use `http://localhost:8080/v1` as the base URL and the Bawaba key as the API key.

<details>
<summary>Without Docker</summary>

You need Go 1.27, PostgreSQL, Redis and [goose](https://github.com/pressly/goose). Create an empty database, then a `.env` file:

```
DATABASE_URL=postgres://USER:PASSWORD@localhost:5432/bawaba?sslmode=disable
REDIS_URL=redis://localhost:6379
MODEL_URL=http://localhost:9090/v1/chat/completions
BACKUP_MODEL_URL=http://localhost:9091/v1/chat/completions
ADMIN_TOKEN=at-least-16-characters
GOOSE_DRIVER=postgres
GOOSE_DBSTRING=${DATABASE_URL}
GOOSE_MIGRATION_DIR=migrations
```

```bash
goose up
psql "postgres://USER:PASSWORD@localhost:5432/bawaba" -f seeds/dev.sql

go run ./cmd/fakemodel                 # terminal 1
go run ./cmd/fakemodel -addr :9091     # terminal 2
go run ./cmd/gateway                   # terminal 3
go run ./cmd/createkey -tenant demo    # terminal 4
```

</details>

## How a request moves through it

```mermaid
flowchart TD
    K[Check the API key] --> L[Rate limit]
    L --> C{In the cache?}
    C -- yes --> E[Answer]
    C -- no --> B[Reserve the maximum cost]
    B --> M[Call the model]
    M -- fails before the first word --> N[Call the next model]
    M --> S[Stream the answer]
    N --> S
    S --> Q[Queue the usage]
    Q --> D[Save it, then replace the reservation with the real cost]
```

### Design decisions

**Reserve, then settle.** The cost of a request is unknown until the answer ends. If the gateway only checked "is there money left?", 100 parallel requests would all see the same money and all pass. So it first blocks the highest possible cost in one atomic step (a Redis Lua script), then gives back the difference.

**Switch only before the first word.** Later, the client would get two different answers glued together. After the first word, the client gets an error event and the connection is cut, so a half answer never looks complete.

**When Redis is down, protect the money.** The rate limit and the cache are skipped, because a short time without them is acceptable. Requests that need a budget check are refused with a 503.

**Usage goes through a bounded queue.** One insert saves up to 100 events. If the queue is full, the request saves its event itself: slower, but nothing is dropped.

**No tenant names in the metrics.** Each label value creates a new time series, so many tenants would fill Prometheus. Usage per tenant is in PostgreSQL.

## Results

Measured with [`cmd/loadtest`](cmd/loadtest/main.go) against the fake model. The gateway, PostgreSQL, Redis, the model and the load test shared one Windows PC (8 logical CPUs), so these numbers show what the gateway adds, not what a server could reach.

| Test | Result |
| ---- | ------ |
| Time added, one client | 1 to 2 ms (median) |
| 500 streams at the same time | 0 failed, first word 2 to 5 ms later (median) |
| 400 parallel requests on a $0.001 budget | 66 accepted, never above the budget |
| 50 identical requests at the same time | 1 paid |

**One fix, found with `pprof`.** With 50 clients, about 20% of the CPU time went to opening connections to the model, because Go keeps only 2 idle connections per server. Keeping up to 200 changed this (average of 3 runs):

| | Before | After |
| --- | --- | --- |
| p99 | 117 ms | 78 ms |
| p95 | 94 ms | 54 ms |
| p50 | 15 ms | 28 ms |

The slowest requests became faster, the typical one slower, and the number of requests per second stayed about the same.

## Tests

```bash
go test ./...
```

The [failure tests](internal/proxy/failure_test.go) run a complete gateway and break one part at a time: Redis stopped, frozen or lost in the middle of an answer, and models that are slow, silent or crash. They check what the client receives and that the budget still matches the bill. They found four bugs, for example a cost that was never counted if Redis stopped during an answer.

They need PostgreSQL (`DATABASE_URL`) and use a temporary schema. CI also runs them with Go's race detector, and tests the Docker setup by stopping a model and Redis.

## Known limits

- Usage waits in memory for about 0.2 s before it is saved. If the gateway crashes, that part is lost.
- If the gateway is stopped while Redis is down, the last costs are in PostgreSQL and in the log, but the budget counter in Redis can be too low.
- The maximum cost is estimated from the text, so it is not reliable for requests with images.
- If a client leaves early, the tokens are estimated (4 characters per token), because the model never sends its count.
- The automatic tests use fake models. Gemini 3.1 Flash-Lite was tested by hand with a few short requests, including one with hidden "thinking" tokens.

## Code

| Path | Role |
| ---- | ---- |
| [`cmd/gateway`](cmd/gateway) | The server |
| [`cmd/fakemodel`](cmd/fakemodel), [`cmd/loadtest`](cmd/loadtest), [`cmd/createkey`](cmd/createkey) | Fake AI provider, load test, API keys |
| [`internal/proxy`](internal/proxy) | Request handling, streaming, timeouts, switching |
| [`internal/admin`](internal/admin) | Admin API and dashboard |
| [`internal/budget`](internal/budget) | Reserve and settle |
| [`internal/usage`](internal/usage) | Usage queue and batch inserts |
| [`internal/breaker`](internal/breaker), [`internal/cache`](internal/cache), [`internal/ratelimit`](internal/ratelimit) | Circuit breaker, cache, rate limit |
| [`migrations`](migrations) | Database tables |
