# MinoChat architecture

## Goal

Customers message the company on WhatsApp or the website chat. An AI assistant
answers from the company's knowledge base. When it can't answer confidently,
the customer asks for a person, or the customer is upset, the conversation is
handed to a human agent. Anything that needs follow-up becomes a ticket with an
owner, a priority and an SLA.

## Decisions

| Area | Choice | Why |
|---|---|---|
| Language | Go only | One language and one binary; strong at webhooks, live connections and background work. |
| UI | Server-rendered HTML with **templ** + **HTMX**, styled with **Tailwind** | No JavaScript framework; templates are checked by the compiler. |
| Router | `chi` | Small and close to the standard library. |
| Database | PostgreSQL 16 + **pgvector** | App data and AI document search in one database. |
| Database access | `pgx` + **sqlc** | Plain SQL turned into typed Go; no ORM. |
| Migrations | **goose**, embedded in the binary | `app migrate up` works anywhere the binary runs. |
| Background jobs | **River** (stored in PostgreSQL) | Jobs can be added in the same transaction as the data they act on; no extra system. |
| Redis | go-redis | Live-event fan-out between instances, rate limits, caching. |
| File storage | Any S3-compatible service (SeaweedFS in development) | WhatsApp media and knowledge-base files. MinIO no longer publishes free images. |
| WhatsApp | Meta WhatsApp Business **Cloud API** (official) | Unofficial libraries risk the number being banned. |
| AI | Provider behind one Go interface | Lets us switch model providers. |
| Multi-company | `organization_id` on every business table from the start | Can serve more than one company later without reworking the schema. |

## Shape: a modular monolith

```
                ┌──────────── single Go binary ────────────┐
 WhatsApp ─────►│ /webhooks/whatsapp   channel adapters     │
 Web widget ───►│ /widget              chat over SSE        │
 Agents ───────►│ /app/*  HTMX + templ (inbox, tickets...)  │──► LLM API
                │ /events SSE hub (live updates to agents)  │
                │ River workers: AI replies, outgoing       │
                │   messages, embeddings, SLA timers        │
                └───────────────┬──────────────────────────┘
                     PostgreSQL + pgvector · Redis · S3
```

The same binary runs as `app serve` (HTTP) or `app worker` (jobs), so each
scales on its own. Code under `internal/` is split by business area (auth,
conversation, channel, ai, kb, ticket, report). Each area owns its handlers,
logic and queries, so it could be split into a separate service later.

### How a message flows (target design)

1. A WhatsApp webhook arrives. Its signature is checked, the message is stored, and a job is queued in the same transaction.
2. If the conversation is in bot mode, the AI worker searches the knowledge base (pgvector) and the model writes a reply, which is sent through the WhatsApp adapter.
3. On a handoff trigger, the conversation moves to the human queue, and agents see it immediately through SSE.
4. An agent replies from the inbox, and a job sends the reply to WhatsApp.
5. The bot or the agent can turn the conversation into a ticket.

### Health endpoints

- `GET /healthz` says whether the process is alive. It never checks dependencies.
- `GET /readyz` returns 503 if PostgreSQL or Redis is unreachable, for load balancers.

## Phase plan

| Phase | Scope | Status |
|---|---|---|
| 0. Foundation | Layout, dev services, config, logging, migrations, job queue, health checks, CI, Docker image | **Done** |
| 1. Auth and users | Login and logout, sessions, password reset, roles (admin, supervisor, agent), permissions, 2FA (TOTP), login rate limit, audit log, user management | Next |
| 2. Conversation core | Contacts, conversations, messages; web chat widget; agent inbox with live updates | |
| 3. WhatsApp | Cloud API webhook and signature check, text, media and buttons, delivery receipts, 24-hour window, template messages | |
| 4. AI assistant | Knowledge base upload, chunking and embeddings, answers from retrieved documents (RAG), guardrails, Malay and English, test playground | |
| 5. Human handoff | Handoff triggers, team queues, auto-assignment, agent status, canned replies, internal notes, give back to bot, AI-suggested replies and summaries | |
| 6. Ticketing | Tickets from chats, status, priority, category, SLA timers and alerts, comments, notifications, ticket lookup on WhatsApp | |
| 7. Reports | Volume, response and resolution times, bot deflection rate, handoff reasons, agent performance, CSAT, CSV export | |
| 8. Go-live | Backups, monitoring, data-protection (PDPA) tooling, load test, deploy pipeline | |
