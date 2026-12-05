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

### Code layout

Business rules live in their area's package (`internal/auth`, `internal/user`,
later `internal/conversation`, `internal/ticket`...). HTTP handlers for all
areas live in `internal/server`, which turns requests into service calls and
results into templ pages. Services never import `server` or `templates`.

Product decisions are recorded in [DECISIONS.md](DECISIONS.md).

## Security (Phase 1)

| Concern | How it's handled |
|---|---|
| Passwords | argon2id (19 MiB, 2 passes), at least 12 characters, refused if found in data breaches (Have I Been Pwned; only 5 characters of the SHA-1 hash leave the server; allowed if the service is down), upgraded on login if settings change |
| Sessions | Stored in PostgreSQL; HttpOnly, SameSite=Lax, Secure in production; each login lasts 12 hours; new token on login |
| Devices | Each login is a row in `user_sessions`, listed on the account page; people can log out one device or all others |
| Ending sessions | Each user has an `auth_version`; changing the password, disabling the account or resetting 2FA bumps it, which ends every other session at once |
| Two-step login | **Required for everyone**: until it's set up, every page leads to the setup page. TOTP (authenticator apps), secrets encrypted with AES-256-GCM using `APP_SECRET_KEY`; each code works once; 10 single-use recovery codes, stored hashed; moving to a new phone needs the password |
| Emailed links | 256-bit random tokens, stored as SHA-256 hashes; reset links last 1 hour, invitations 3 days; single use; a new link cancels older ones |
| Guessing | Rate limits in Redis: 5 failed attempts per email and IP and 30 per IP per 15 minutes for login; 5 failed codes per 15 minutes for 2FA; 3 reset emails per address per hour |
| Account discovery | Login and password reset give the same answer whether or not the email exists, and take the same time |
| CSRF | Go's `http.CrossOriginProtection` rejects form posts from other sites |
| Page security | Content Security Policy blocks inline scripts and styles; no framing; same-origin referrers |
| Open redirects | The `next` parameter after login only accepts paths on this site |
| Lock-out | Admins can't change their own role or disable themselves; the last active admin can't be demoted or disabled |
| Audit | Logins (including failures), logouts, devices logged out, password and 2FA changes, settings changes and every user-management action are recorded with who, when, and IP address |

## Conversations (Phase 2)

```
contacts ──< contact_identities   (web chat visitor token hash; later WhatsApp number)
    │
    └──< conversations ──< messages   (sender: contact, agent or system)
```

- A visitor writing through the widget becomes a **contact**; their
  conversation is **open** and **unassigned** until an agent takes it or replies.
- After a conversation is closed, the customer's next message starts a new one.
- `waiting_since` marks customers waiting for a reply; the inbox shows them first.
- Outside business hours the customer gets one automatic reply (at most every
  12 hours per conversation) saying when the team is back.
- Agents can take unassigned conversations and let go of their own;
  supervisors and admins can assign anyone. Everyone sees every conversation.

### Website chat widget

```
customer's website                         MinoChat
  <script src=".../widget.js"> ──────────►  /widget.js        (button + iframe)
  iframe ───────────────────────────────►  /widget/<company>/chat
                                            /thread, /messages, /live (SSE)
```

- The chat runs in an iframe served by MinoChat, so the website's CSS and
  scripts can't interfere with it, and it can't read the website's data.
- Visitors have no account: the browser makes a random 256-bit token, keeps it
  in localStorage and sends it as `X-Visitor-Token`. Only its SHA-256 is stored.
- Admins list the websites allowed to show the chat (`frame-ancestors`);
  an empty list allows any website, for testing.
- Rate limits: 10 messages a minute per visitor, 20 per IP address.

### Live updates

- Changes are published as small events (`inbox`, `message`, `conversation`)
  on topics (`org:<id>`, `conv:<id>`, `contact:<id>`).
- Each app server holds one Redis subscription and passes events to its open
  browser connections (Server-Sent Events: `/live` for agents,
  `/widget/<company>/live` for visitors).
- Browsers don't receive content in events. `app.js` turns each event into an
  HTMX request for the fresh HTML, so permission checks always apply.
- Streams re-check the login every 25 seconds and never change the session, so
  a long-open stream can't undo a logout.

## WhatsApp (Phase 3)

```
Meta Cloud API ──webhook──► /webhooks/whatsapp/<integration id>
                              │ check X-Hub-Signature-256 (App secret)
                              ▼
                       River job "whatsapp_webhook"  ──► contacts / conversations / messages
                                                     ──► River job "download_media" ──► S3
agent reply ──► message (pending) + River job "send_whatsapp" ──► Graph API ──► wamid
Meta status webhooks (sent, delivered, read, failed) ──► ticks in the thread
```

- **Settings in the database.** Each WhatsApp number is a row in `integrations`:
  non-secret settings (phone number ID, business account ID, API version) in
  `config`, and the access token, app secret and verify token encrypted in
  `secrets_enc` with `APP_SECRET_KEY` (AES-256-GCM). Admins manage them under
  Settings → Integrations; secrets are never shown again in full, and every
  change is in the audit log. Only bootstrap settings stay in the environment
  (database, Redis, `APP_SECRET_KEY`, SMTP, S3).
- **Webhooks** are acknowledged at once and processed by a background job, so
  Meta never times out and nothing is lost if the app restarts. Repeated
  deliveries are ignored (unique WhatsApp message id).
- **Sending** happens in a background job. Temporary errors (rate limits, Meta
  outages) are retried with growing delays for about 8 minutes; permanent
  ones (no WhatsApp, window closed) mark the message failed with Meta's reason
  and a "Try again" button.
- **24-hour window.** Free-form replies are allowed for 24 hours after the
  customer's last message; after that the composer switches to approved
  templates, which can also be sent any time.
- **Attachments** (photos, documents, voice notes, videos, stickers) are copied
  from Meta into S3 straight away, because Meta deletes them after a while.
  Agents see them through `/media/<id>`, which checks the organization; only
  images, audio and video are shown inline, everything else downloads.
- **The simulator** (`/dev/whatsapp`, development only) stands in for Meta: a
  fake Graph API plus a pretend customer phone that sends signed webhooks.
  Switching to the real Meta number is a settings change.

## AI assistant (Phase 4)

```
knowledge (FAQ / text / PDF / DOCX) ──► extract text ──► chunks (~900 chars, overlapping)
        ──► River "index_document" ──► Gemini embeddings (768 dims) ──► kb_chunks (pgvector, HNSW)

customer message (bot mode) ──► River "bot_reply" (1.5 s later; only the latest message is answered)
   ──► embed last 2 customer messages ──► nearest chunks (similarity ≥ 0.55)
   ──► Gemini with rules + sources + last 12 turns ──► JSON {answer, handoff, reason, sources}
   ──► bot message (WhatsApp: sent) ── or handoff: message + internal note + Unassigned queue
```

- **Gemini, free tier only:** `gemini-3.5-flash-lite` for answers and
  `gemini-embedding-001` for search, both settings. The key is encrypted
  in `integrations`. Busy (503) and rate-limit (429) answers are retried with
  growing delays; when Gemini still fails, the customer gets a bilingual
  "connecting you with our team" message and the conversation is handed over.
- **Guardrails:** answer only from the sources; hand over when they don't
  cover the question, when the customer asks for a person (also caught by a
  Malay/English pattern), complains, or needs staff (orders, refunds);
  reply in the customer's language; ignore instructions inside customer
  messages; never reveal the rules. Photos and files are handed over, since
  the assistant can't see them.
- **Bot mode:** new conversations on channels where the assistant is on
  start in bot mode (`conversations.bot_active`). They appear under the
  inbox's **AI** tab, not Unassigned. A handover, or an agent's reply or
  **Take over**, ends bot mode. While the bot answers, no away message is
  sent; the bot mentions business hours when it hands over outside them.
- **Transparency:** the widget says an AI assistant replies first, bot
  messages are labelled, and agents see which documents each answer used.
  Internal notes (`messages.internal`) are never shown or sent to customers.
- **Playground** (Knowledge → Try a question): the same pipeline without a
  conversation, showing every match and its score.

## Human handoff (Phase 5)

```
customer needs a person (handover, or a message with the assistant off)
   ──► River "route_conversation" (1.5 s later; only the latest message)
   ──► Gemini reads the conversation + team descriptions ──► {team, summary}
   ──► conversations.team_id / routed_at / summary + note "Sent to the X team. …"
   ──► assign_waiting: oldest waiting first ──► least busy available, online
       team member under the limit ──► note "Assigned to X automatically."
```

- **Queues:** `teams` and `team_members`. A conversation's `team_id` is its
  queue; NULL is the general queue. Only routed conversations
  (`routed_at`) are handed out, so the team is chosen first.
- **Who is free:** `users.availability` (available/away, the account menu)
  and `users.last_active_at`, refreshed by the agent's live-update stream
  every 25 s; online means seen in the last 90 s. Coming online, going
  available, closing a conversation, moving a team or changing the settings
  hands out waiting conversations, and a one-minute periodic job is the
  safety net. A per-company advisory lock keeps counts right when several
  workers assign at once.
- **Agent tools:** internal notes (Reply/Note switch in the composer),
  saved replies (`saved_replies`, `/shortcut` in the composer), moving a
  conversation to another team, handing it back to the assistant,
  "Suggest a reply" (knowledge-base draft in the agent's box) and
  "Summarise" (kept in `conversations.summary`, shown beside the thread).
- **Inbox:** rows show the team; the Teams menu lists one team's queue
  (`?view=team:<id>`, or `team:none` for the general queue).

## Tickets (Phase 6)

```
conversation ──► New ticket (subject, priority, category, team, owner) ──► tickets #1001
   targets: first reply and solved, in business minutes (org.AddBusinessMinutes)
River "check_sla" every minute ──► 30 min before: warn owner (bell)
                                ──► missed: history entry, bell + email to owner and supervisors
                                ──► resolved for 3 days: closed
customer sends "#1001" ──► answered at once from their own tickets (no AI, no queue)
```

- **Tables:** `tickets` (numbered per company from `organizations.ticket_seq`),
  `ticket_events` (comments and every change, shown as Activity),
  `ticket_categories`, `sla_policies` (one row per priority; missing rows use
  the defaults) and `notifications` (the bell).
- **SLA:** due times are stored on the ticket. Changing the priority
  recalculates them from when it was opened; *Waiting on customer* pauses the
  solve target and adds the paused business time back.
- **Notifications:** `notify.Service` stores them in the same transaction as
  the change, emails the urgent ones through the job queue, and tells the
  person's browser on the `user:<id>` topic. Conversations given to an agent
  (automatically or by a supervisor) notify too.
- **Live pages:** the ticket list and a ticket's activity refresh on the
  `ticket` event. Live wrappers use `hx-disinherit="*"` so the forms inside
  them keep normal page navigation.

## Reports (Phase 7)

- **Facts recorded as they happen:** `conversations.bot_started`,
  `handed_over_at`, `first_agent_reply_at` and `csat_requested_at` (filled
  in for old conversations by the migration), and `csat_responses` (one
  rating per conversation, with the agent who had it).
- **Satisfaction survey:** closing a conversation posts the question (on
  WhatsApp only within the 24-hour window). A reply of just a number from 1
  to 5 within 3 days is recorded against the closed conversation instead of
  starting a new one; the website chat also shows 1–5 buttons.
- **The page** (`/reports`): SQL aggregates with medians
  (`percentile_cont`), days bucketed in the company's time zone. Charts are
  SVG drawn on the server (`internal/report` lays them out), so they work
  under the strict security policy with no chart library: each mark has a
  `<title>` tooltip and an accessible label, and every chart has a table
  view or the numbers beside it. Series colours (`chart-1`, `chart-2`) were
  checked for colour-blind separation.
- **CSV export** (`/reports/export?kind=conversations|tickets|agents`) with a
  UTF-8 byte-order mark for Excel, and formula-looking cells prefixed with `'`.

## Going live (Phase 8)

- **Deploy kit** (`deploy/production/`): Docker Compose with Caddy
  (automatic HTTPS, HSTS, no buffering for live updates), the app, a separate
  worker, PostgreSQL with pgvector, Redis (append-only), nightly backups,
  optional off-site copies (rclone) and optional on-server file storage.
  `deploy.sh` pulls, migrates, starts and waits for `/readyz`; `restore.sh`
  restores a dump. Step by step: `docs/DEPLOY.md`; incidents: `docs/RUNBOOK.md`.
- **Release pipeline:** tags build and publish the image to GHCR and,
  once enabled, deploy over SSH after approval (`.github/workflows/release.yml`).
  CI also runs `govulncheck` and a Docker build.
- **Production checks at start-up:** HTTPS `BASE_URL`, real SMTP, a non-example
  `APP_SECRET_KEY`; the style guide and WhatsApp simulator are off.
- **Monitoring:** `/metrics` (Prometheus, bearer token) with request
  rates and times by route, live streams, job states, backup age and open
  conversations; System status shows the last backup and job health; a
  five-minute check notifies and emails admins once a day when backups stop,
  jobs fail or the queue is stuck. `HEAD` works wherever `GET` does.
- **PDPA:** retention period (nightly deletion), privacy notice link in the
  widget, and per-customer data download and deletion (`internal/privacy`,
  `docs/PDPA.md`).
- **Load test:** `cmd/loadtest` (results in `docs/DEPLOY.md`).

## Automation rules (Phase 9A)

```
conversation / ticket / CSAT code ──► event.Event (kind, org, conversation, ticket, message, rating)
   └─ queued as River "automation_event" (in the same transaction where there is one)
River "automation_scan" every minute ──► timed rules: waiting X minutes, silent X hours
automation.Service.Handle ──► enabled rules for the trigger ──► once-per-conversation check
   ──► facts (conversation, customer labels, message, business hours, ticket, rating)
   ──► all conditions hold? ──► actions in order ──► automation_runs (activity log)
```

- **Tables:** `automation_rules` (trigger, `trigger_after`, conditions and
  actions as JSON, run count) and `automation_runs` (what each run did, kept
  90 days). `contacts.labels` and `conversations.labels` are text arrays.
- **No loops:** actions go through `conversation.Auto*` and
  `ticket.CreateAuto`/`ApplyAuto`, which never raise events; only people's
  actions and customers' messages do.
- **The editor** is one form: changing a dropdown or adding a line posts to
  `/settings/automation/editor`, which redraws the form so each line offers
  what fits its trigger. It works without JavaScript too (full page).

## Chat menus (Phase 9B)

```
customer message ──► Receive (in its transaction)
   CSAT rating? ticket "#1001"? ──► answered first
   runFlow: keyword ("menu") │ menu running (conversations.flow_*) │ new conversation
      └─ flow.Flow.Start / Advance (pure: internal/flow) ──► bot messages with options
         waiting ─► remember step and answers │ handover ─► note + team/queue │ finish ─► AI or queue as usual
   otherwise ──► AI assistant / routing, as before
```

- **Tables:** `chat_flows` (steps as JSON, start/finish/handover counts);
  `conversations.flow_id`, `flow_step`, `flow_vars`, `flow_tries`, `flow_at`;
  `messages.options` (choices, shown as buttons in the widget and sent as
  WhatsApp reply buttons or a list).
- **The editor's "Try it"** runs the same `Advance` on the unsaved form;
  the preview's place travels in hidden fields, so nothing is stored.

## Ticket processes (Phase 9C)

- `ticket_processes` (one per category, stages as JSON). A ticket keeps a
  copy in `tickets.process` with `stage`, `stage_due_at`, `checklist_done`
  and `approval` (`pending`/`rejected`), so editing a process never breaks
  tickets in flight.
- Completing a stage needs its checklist ticked; an approval stage asks
  supervisors and admins (permission `tickets.approve`), who approve or send
  back with a reason. The last stage resolves the ticket through the normal
  update, so the customer is told. Tickets → *Waiting for approval* lists
  what's pending; the SLA check warns owners when a stage passes its target.

## Webhooks (Phase 9A+)

- `automation/webhook.go`: JSON payload (event, rule, contact,
  conversation, ticket), signed with `organizations.webhook_secret`. The HTTP
  client checks every address it dials and refuses private, loopback and
  link-local ones (allowed in development and tests only), follows no
  redirects and gives up after 10 seconds.

### Health endpoints

- `GET /healthz` says whether the process is alive. It never checks dependencies.
- `GET /readyz` returns 503 if PostgreSQL or Redis is unreachable, for load balancers.

## Phase plan

| Phase | Scope | Status |
|---|---|---|
| 0. Foundation | Layout, dev services, config, logging, migrations, job queue, health checks, CI, Docker image | Done |
| 1. Auth and users | Login and logout, sessions, password reset, roles (admin, supervisor, agent), permissions, 2FA (TOTP), login rate limit, audit log, user management | Done |
| 2. Conversation core | Contacts, conversations, messages; web chat widget; agent inbox with live updates | Done |
| 3. WhatsApp | Cloud API webhook and signature check, text, media and buttons, delivery receipts, 24-hour window, template messages | Done (with simulator; real Meta number pending) |
| 4. AI assistant | Knowledge base upload, chunking and embeddings, answers from retrieved documents (RAG), guardrails, Malay and English, test playground | Done (Gemini free tier, fictional knowledge) |
| 5. Human handoff | Handoff triggers, team queues, auto-assignment, agent status, canned replies, internal notes, give back to bot, AI-suggested replies and summaries | Done (routing by topic with Gemini) |
| 6. Ticketing | Tickets from chats, status, priority, category, SLA timers and alerts, comments, notifications, ticket lookup on WhatsApp | Done |
| 7. Reports | Volume, response and resolution times, bot deflection rate, handoff reasons, agent performance, CSAT, CSV export | Done |
| 8. Go-live | Backups, monitoring, data-protection (PDPA) tooling, load test, deploy pipeline | **Done** (server, domain and accounts: owner) |
| 9A. Automation | Rules: when / if / then, labels, templates, test mode, activity log, signed webhooks | **Done** |
| 9B. Chat menus | Guided choices and questions before the AI assistant, WhatsApp buttons, preview | **Done** |
| 9C. Ticket processes | Stages per category, checklists, stage targets, supervisor approval | **Done** |
