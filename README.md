# MinoChat

Customer chat platform: an AI assistant that answers customers on WhatsApp and
web chat, hands the conversation to a human agent when it can't answer, and
tracks follow-ups as tickets.

Built as one Go binary with server-rendered HTML (templ + HTMX), PostgreSQL
(with pgvector), Redis and a PostgreSQL-backed job queue (River).

See [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) for the design and the phase plan,
[docs/DECISIONS.md](docs/DECISIONS.md) for confirmed product decisions, and
[docs/DESIGN.md](docs/DESIGN.md) for the UI design system (preview it at /styleguide).

## Requirements

- Go 1.26+
- Docker (for PostgreSQL, Redis, S3 storage and Mailpit)
- make, curl

## Getting started

```bash
make tools      # install templ, sqlc and the Tailwind CLI
make up         # start PostgreSQL, Redis, S3 storage, Mailpit (creates .env)
make migrate    # create the database tables
make admin org="Mino.AI" name="Your Name" email=you@company.com
make dev        # run the web server with live reload
```

`make admin` prints a link. Open it to set your password, then log in at
http://localhost:8080. Everyone must set up two-step login on first login, so
have an authenticator app ready (Google Authenticator, Microsoft Authenticator,
1Password...). Then invite your team under **Users**; in development their
invitation emails land in Mailpit at http://localhost:8025. Company name, time
zone and business hours are under **Settings**.

In development, background jobs (such as sending email) run inside the web
server (`EMBEDDED_WORKER=true`). In production, run `app worker` as a separate
process and set `EMBEDDED_WORKER=false`.

### Trying the website chat

Under **Settings → Website chat** you'll find a line of code for your website.
To try it locally, save this as `test.html` somewhere outside the project:

```html
<!DOCTYPE html>
<html><body>
  <h1>My test shop</h1>
  <script src="http://localhost:8080/widget.js" data-company="mino-ai" async></script>
</body></html>
```

Serve that folder on another port (for example `python3 -m http.server 9000`)
and open http://localhost:9000/test.html. Messages appear in the **Inbox** as
they arrive, and replies appear in the chat window straight away.

### Trying WhatsApp without a Meta account

Open **Settings → Integrations → Open the WhatsApp simulator** (development
only) and click **Connect the simulator**. The page then plays a customer's
phone: what you type arrives in the inbox, and replies come back to the phone
with delivered and read ticks. You can also send a photo, a PDF or a location.
Numbers ending in 000 can't receive messages, to try failed deliveries.

See [docs/WHATSAPP.md](docs/WHATSAPP.md) for connecting a real number.

### Trying the AI assistant

1. Get a free Gemini API key at https://aistudio.google.com/apikey.
2. **Settings → AI assistant**: paste the key and save (it's tested straight away).
3. **Knowledge → Add sample content (fictional)**, or add your own FAQs and documents.
4. **Knowledge → Try a question** to see answers and the documents they used.
5. Back in **Settings → AI assistant**, switch it on for website chat and/or WhatsApp.

New conversations are answered by the assistant (see the inbox's **AI** tab)
until it hands over or an agent takes over. To check the real API from the
command line: `GEMINI_LIVE=1 GEMINI_API_KEY=... go test -run Live ./internal/gemini/`.

### Trying teams and automatic assignment

1. **Settings → Teams → Add a team**: for example *Technical support* with
   "Wi-Fi setup, pairing, blinking lights, faults and warranty repairs", and
   tick who's in it.
2. Invite an agent under **Users**, log in as them in another browser and
   leave the inbox open (they're **Available** in the account menu).
3. Ask a matching question in the website chat (and ask for a person if the
   assistant is on). The conversation is sent to the team and given to the
   agent, with a short summary.
4. In the conversation: type **/** for saved replies (add them under
   **Saved replies**), switch to **Note for your team** for internal notes,
   try **Suggest a reply** and **Summarise**, or **Hand back to Mino**.

### Trying tickets

1. **Settings → Tickets → Add suggested categories** (and adjust the targets).
2. In a conversation, click **New ticket**: the subject and details come from
   the conversation, and the customer can be told the number.
3. From the customer's side (widget or WhatsApp simulator), send **#1001** to
   get the ticket's status.
4. Tickets have comments, history and targets; the **bell** shows what needs
   you, and missed targets are emailed.

### Trying reports

Close a conversation from the inbox: the customer is asked to rate it (1–5).
Then open **Reports** (admins and supervisors) for volume, how much the AI
assistant handled alone, reply and close times, handover reasons,
satisfaction, tickets and each person's numbers; **Download CSV** exports them.

Run `make help` for every command.

## Dev services

| Service | Address |
|---|---|
| App | http://localhost:8080 |
| PostgreSQL + pgvector | localhost:5432 (user/pass/db: `minochat`) |
| Redis | localhost:6379 |
| S3 storage (SeaweedFS) | http://localhost:8333 (keys in `.env.example`) |
| Mailpit (catches test emails) | http://localhost:8025 |

## Commands

```
app serve                    web app and webhooks
app worker                   background jobs
app migrate [up|down|status] database schema
app create-admin -org "Company" -name "Full Name" -email you@company.com
app version
```

## Project layout

```
cmd/app/            entry point (serve, worker, migrate)
internal/
  platform/         config, logging, database, redis
  auth/             passwords, two-step login, roles and permissions
  user/             inviting and managing users
  org/              company settings: name, time zone, business hours, widget
  conversation/     contacts, conversations, messages, assignment
  realtime/         live-update events (in memory, shared through Redis)
  integration/      connections to other services; secrets encrypted
  whatsapp/         Meta Graph API client and webhook format
  gemini/           Gemini API client (answers and embeddings, with retries)
  knowledge/        knowledge base: text extraction, chunking, search
  assistant/        the AI assistant: prompt, guardrails, handover
  audit/            the audit log
  server/           router, sessions, middleware, HTTP handlers
  jobs/             background job workers
  store/            generated by sqlc from db/queries (do not edit)
db/
  migrations/       goose SQL migrations (embedded in the binary)
  queries/          SQL for sqlc
web/
  templates/        templ components (*.templ; *_templ.go is generated)
  static/           CSS, htmx, images (embedded in the binary)
  styles/           Tailwind input
deploy/             docker-compose and Dockerfile
docs/               architecture and decisions
```

## Working on the code

- **SQL**: add a query to `db/queries/*.sql`, then run `make generate`.
- **Schema change**: `make migration name=add_tickets`, edit the file, then `make migrate`.
- **Templates and CSS**: `make dev` regenerates them as you save.
- Generated code is committed. CI fails if it is out of date, so run `make generate` before committing.
- Before pushing: `make check` (formatting, vet, tests). The end-to-end tests
  in `internal/server` need `TEST_DATABASE_URL` (set in `.env`) and the dev
  database running; they create and drop their own throwaway databases.

## Production checklist

- `APP_ENV=production` (secure cookies, JSON logs, no style guide).
- A new `APP_SECRET_KEY` from `openssl rand -base64 32`. Keep it safe and never
  change it: it encrypts two-step login secrets.
- `BASE_URL` set to the public https address, so emailed links work.
- Real SMTP settings (`SMTP_HOST`, `SMTP_PORT`, `SMTP_USERNAME`, `SMTP_PASSWORD`, `MAIL_FROM`); Mailgun values are in `.env.example`.
- `S3_ENDPOINT`, `S3_ACCESS_KEY`, `S3_SECRET_KEY`, `S3_BUCKET` for attachments.
- A public HTTPS `BASE_URL`, so Meta can reach the WhatsApp webhook.
- Outbound HTTPS to `graph.facebook.com` for WhatsApp and `generativelanguage.googleapis.com` for Gemini.
- Outbound HTTPS to `api.pwnedpasswords.com` for the breached-password check (or `BREACHED_PASSWORD_CHECK=false`).
- `TRUST_PROXY_HEADERS=true` only behind your own reverse proxy or load balancer.
- `EMBEDDED_WORKER=false`, with `app worker` running separately.
