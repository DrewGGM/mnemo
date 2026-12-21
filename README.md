# mnemo

Long-term memory for LLM agents, as a small Go library and a self-hostable service backed by PostgreSQL and nothing else.

**Status: milestone M2 of [docs/plan](docs/plan/README.md) (foundations); the M1 decision (does fact extraction pay off?) is deferred until its run on 60 questions finishes.** The service stores messages as episodes and, when a chat model is configured, extracts append-only facts from them in a job queue kept in PostgreSQL, run by the service's own worker (`POST /v1/episodes` answers with the `job_id`, `GET /v1/jobs/{id}` tells its state, and `?wait=true` waits up to 60 s for it). Recall searches episodes and facts by vector similarity and by full text, and facts by the entities the query names, fuses the lists by reciprocal rank and, with `as_of`, returns the facts valid at that date, over REST; over MCP (stdio) it returns episodes. Chat and embedding models are reached through OpenAI-compatible adapters. The evaluation harness runs the baselines and mnemo with real reader and judge models, but the M1 run on 60 development questions has not finished, so every benchmark cell below still says "pending". Every `/v1` request needs an API key, bound to a tenant whose rows PostgreSQL row-level security isolates. A new fact that contradicts a stored one supersedes it and keeps the old one as history (`GET /v1/subjects/{subject}/timeline`). The reranker and the context block are not built yet.

## The problem

An agent forgets everything between sessions unless the application re-sends the whole history, which costs tokens on every turn and stops working once the history outgrows the context window. The obvious fix, embedding old messages and retrieving the top-k, breaks on exactly the cases that matter: facts that change ("moved from Bogotá to Medellín"), questions about when something was true, and questions whose answer is spread over several sessions.

Several mature projects already address this (Mem0, Zep/Graphiti, Letta). They are Python-first, and the graph-based ones need a dedicated graph database. Their published benchmark numbers are also hard to compare: vendors have publicly disputed each other's LoCoMo results, and an independent audit found errors in that benchmark's answer key (see [docs/evaluation-plan.md](docs/evaluation-plan.md)).

## What mnemo does

- Stores every message as an immutable **episode** (episodic memory).
- Extracts atomic **facts** from conversations (semantic memory), each linked to the episodes it came from.
- Resolves conflicts by **superseding** instead of overwriting: the old fact keeps its validity interval, so "where did I live before Medellín?" still has an answer.
- **Consolidates** (merges duplicates, summarizes old episodes) and **forgets** (decay-based archiving, plus hard deletion on request).
- Retrieves with **hybrid search**: vector similarity, PostgreSQL full-text search and a small entity/relationship graph, fused with reciprocal rank fusion and optionally reranked. The read path never calls a generative model.
- Isolates **tenants** with row-level security, and binds each credential to a tenant and optionally to a single subject.
- Exposes the same operations three ways: a Go package, a REST API, and an **MCP server** (stdio and Streamable HTTP).
- Ships an **evaluation harness** that reports accuracy on a public benchmark against three baselines, with latency p50/p95 and token cost per turn.

## What is different

| | mnemo (planned) | Mem0 | Graphiti (Zep) | Letta |
|---|---|---|---|---|
| Language | Go | Python, TypeScript | Python | Python |
| Licence | MIT | Apache-2.0 | Apache-2.0 | Apache-2.0 |
| Storage required | PostgreSQL + pgvector | not stated in README | Neo4j, FalkorDB or Neptune | not stated in README |
| Changed facts | superseded, validity interval kept | README describes ADD-only extraction | invalidated, validity window kept | not stated in README |
| Auth and tenant isolation in the open-source server | built in | not verified | reference servers ship without auth | not verified |

Sources: [mem0ai/mem0](https://github.com/mem0ai/mem0), [getzep/graphiti](https://github.com/getzep/graphiti), [letta-ai/letta](https://github.com/letta-ai/letta), READMEs read on 2026-11-19. "Not stated" means the README did not say, not that the feature is absent.

mnemo is not trying to beat these projects on features. The bet is narrower: a memory layer small enough to read in an afternoon, with one database, and a benchmark anyone can re-run with one command.

## Benchmark (planned)

Headline: accuracy on **LongMemEval_S** (500 questions, about 115k tokens of history per question, [repository](https://github.com/xiaowu0162/LongMemEval)), same reader model and same judge for every row.

| System | Accuracy | Knowledge-update | Temporal | Reader tokens / question | Recall p50 / p95 | Cost / turn |
|---|---|---|---|---|---|---|
| No memory | pending | pending | pending | pending | n/a | pending |
| Full context | pending | pending | pending | pending | n/a | pending |
| Plain vector top-k | pending | pending | pending | pending | pending | pending |
| **mnemo** | pending | pending | pending | pending | pending | pending |

Secondary: LoCoMo (10 conversations, categories 1-4), reported with its known defects. Ablations (lexical leg, facts, temporal validity, graph, reranker, consolidation, forgetting) are specified in [docs/evaluation-plan.md](docs/evaluation-plan.md).

Numbers published by other projects are listed in the evaluation plan with their sources. They were produced with different reader models, judges and protocols, so they are context, not rows of the table above.

## Planned architecture

One Go binary (`mnemo serve`) with an in-process worker, one PostgreSQL database. Writes are split in two: the episode is stored and acknowledged immediately; fact extraction runs as a job from a queue kept in the same database. Language models and embedding models are reached through OpenAI-compatible HTTP endpoints, so the service runs against a hosted provider or a local model without code changes.

```
agent / app ──REST / MCP / Go API──▶ mnemo ──SQL──▶ PostgreSQL (pgvector, full-text, pg_trgm)
                                       │
                                       └──HTTPS──▶ chat model · embedding model · reranker (optional)
```

Details, diagrams, data model and API: [docs/architecture.md](docs/architecture.md).

## Running the service

Requires Docker with Compose. The stack builds the image on first start (add `--build` after a change), starts PostgreSQL, applies the migrations and publishes the service on `127.0.0.1:8080`. Tenants and API keys are created only by the admin subcommands, in a throwaway container of the `admin` service; the key is printed once and only its SHA-256 is stored:

```
docker compose up -d --wait
curl -fsS http://127.0.0.1:8080/readyz
tenant="$(docker compose run --rm -T admin tenant create demo)"
key="$(docker compose run --rm -T admin key create --tenant "$tenant" --scopes read,write)"
curl -fsS -X POST http://127.0.0.1:8080/v1/episodes -H "Authorization: Bearer $key" -H 'Content-Type: application/json' -d '{"subject":"demo","session_id":"s-1","messages":[{"role":"user","content":"I moved to Medellin last spring"}]}'
curl -fsS -X POST http://127.0.0.1:8080/v1/recall -H "Authorization: Bearer $key" -H 'Content-Type: application/json' -d '{"subject":"demo","query":"where do I live?","max_tokens":500}'
```

The Compose service gets no model variables: it embeds with a deterministic fake meant for tests and does not extract facts. To use real models, run `mnemo serve` outside Compose with `MNEMO_LLM_*` and `MNEMO_EMBED_*` set (the variables are listed in [CONTRIBUTING.md](CONTRIBUTING.md) §2).

Every `/v1` route answers 401 without a valid `Authorization: Bearer` key and 403 when the key lacks the route's scope (`read`, `write` or `admin`). A key created with `--subject <id>` reaches only that subject. A fact of another tenant answers 404, exactly like one that does not exist. `/v1` reads only `application/json` bodies and answers 422 to a field it does not know. Each key gets 50 requests a second, with bursts of 100, and each client address one failed authentication a second, with bursts of 20; past either, the answer is 429 with `Retry-After`. A valid key is never refused for its address's failures, so clients behind one proxy do not lock each other out. The contract is [api/openapi.yaml](api/openapi.yaml). The service speaks plain HTTP: beyond loopback, put a proxy that terminates TLS in front of it, or the keys travel unencrypted. A leaked key is revoked by hand with SQL as `mnemo_admin`, as [CONTRIBUTING.md](CONTRIBUTING.md) §6 shows. `mnemo mcp` still serves the development tenant of the first migration, with the subject in `MNEMO_MCP_SUBJECT`, until MCP takes a key (task T-029 of the plan). Commands for tests, linters and the harness are in [CONTRIBUTING.md](CONTRIBUTING.md) (Spanish).

Every model call is recorded with its tokens, per tenant, and `GET /v1/usage?from=&to=&group_by=operation|model` (scope `read`) reports them for the key's tenant, or its subject when the key is bound to one; recall answers carry `usage` and `timings_ms` per stage. A tenant's extraction may spend 1,000,000 tokens per UTC day by default (`MNEMO_EXTRACT_DAILY_TOKENS`, `0` for no cap); past it, writes are stored, answer `extraction_postponed: true`, and their extraction waits for the next day. `GET /metrics` serves request, recall-stage, job, token, provider-error and refused-credential series in the Prometheus text format, with the depth of the job queue and the pool in use. It takes no credential and never holds memory content, but it shows model names and the queue of every tenant, so expose it only to the scraper. The service stops at start if the database holds vectors of another embedding model than the configured one. Once a day the worker deletes ended jobs after 30 days (failed extractions excepted), idempotency keys after 24 hours and usage events after 180 days.

### Data sent to model providers

With `MNEMO_EMBED_*` set, the embedding endpoint receives the text of every stored message, of every extracted fact and of every recall query. With `MNEMO_LLM_*` set, each extraction sends the chat endpoint the new messages of the request and up to four earlier messages of the same session, with their dates and roles, besides the extraction prompt. With models served on loopback (for example Ollama) none of this leaves the machine. Until the trust levels of task T-025 land, a stored `tool` or `system` message can also yield facts that recall returns like any other, so do not feed it third-party tool output.

## Repository layout

```
README.md            this file
CONTRIBUTING.md      conventions, commands, Definition of Done
LICENSE              MIT
docs/
  blueprint.md       index of the design documents (start here)
  prd.md             problem, goals, metrics, requirements (FR-n)
  architecture.md    structure, data model, public API, diagrams
  adr/               architecture decision records
  security-baseline.md   threat model, controls, deletion
  quality-baseline.md    fitness functions, CI gates, reliability
  testing-strategy.md    test types per component, validation levels
  evaluation-plan.md     benchmarks, metrics, baselines, ablations
  open-questions.md      unresolved points and assumptions to confirm
  plan/              milestones and the ordered task list
*.go                 root package: the public Go API
cmd/mnemo/           binary: serve, migrate, mcp
internal/            config, store (all SQL and migrations), extract (fact extraction),
                     provider (OpenAI-compatible chat and embeddings), httpapi, mcpserver
deploy/initdb/       database roles created on first start
test/e2e/            end-to-end test against the Compose stack
tools/               architecture and dependency checkers run in CI
eval/                Python evaluation harness (mnemo-eval)
Dockerfile, docker-compose.yml
```

Still planned: resolution, retrieval and policy packages under `internal/`, and `api/openapi.yaml`.

The documents under `docs/` are written in Spanish.

## Licence

MIT. See [LICENSE](LICENSE). Benchmark datasets are downloaded at run time and are not redistributed here; LoCoMo is CC BY-NC 4.0.
