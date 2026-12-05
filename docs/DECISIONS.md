# Decisions

Product decisions confirmed by the owner, with the date. Newest first.

## Phase 9B–9C defaults: chat menus, ticket processes, webhooks (5 December 2026)

Chosen while building the rest of Phase 9; change any of them by asking.

| Topic | Default |
|---|---|
| Chat menus: who | Admins (Settings → Chat menus), up to 20 menus of up to 30 steps |
| Chat menus: steps | Offer choices (2–10, up to 24 characters, WhatsApp's limit), ask a question (any text, a number, email or phone), send a message, pass to a person (optionally a chosen team), finish |
| Chat menus: when | On every new conversation (before the AI assistant), and/or when the customer sends a word such as "menu"; per channel or both. A word never takes a customer away from an agent who has them |
| Chat menus: safety | 3 answers that don't fit hand over to a person; a menu lapses after 30 minutes without an answer, or when an agent takes over; answers are noted for the team on handover |
| WhatsApp choices | Reply buttons for up to 3 short choices, otherwise a list; the customer's tap comes back as the choice's words |
| Ticket processes | One per ticket category; 2–12 stages, each with an optional checklist (up to 10 items), a target in business hours, and optional approval |
| Approvals | Supervisors and admins approve or send back (with a reason); someone else must approve your own request unless you're the only approver; approvers are notified by bell and email |
| Process changes | Tickets keep a copy of the process they started with; moving an open ticket into a category with a process starts it; finishing the last stage solves the ticket and tells the customer |
| Stage targets | Owner warned once when a stage passes its target |
| Webhooks | Rule action "Send to another system": JSON POST, signed (`X-MinoChat-Signature: t=…,v1=HMAC-SHA256(secret, t.body)`), 10-second limit, no redirects, private addresses refused, https only in production; failures show in the activity log and aren't retried |
| New rule pieces | Trigger "a ticket is about to miss its target" (once per ticket); actions "give back to the AI assistant" and "start a chat menu" |

## Phase 9A defaults: automation rules (5 December 2026)

Chosen while building Phase 9A; change any of them by asking.

| Topic | Default |
|---|---|
| Who manages rules | Admins (Settings → Automation); every change is in the audit log |
| Triggers | A conversation starts; a customer sends a message; a customer has waited for a person X minutes (5–1440); the customer hasn't replied to the team for X hours (1–168); a conversation is closed; a customer rates it; a ticket is opened |
| Conditions (all must hold) | Message mentions any of some words; channel; business hours; team; assignee; customer label; conversation label; AI answering; rating; ticket priority and category |
| Actions | Send to a team; assign; add a label; send a saved reply; leave a note; open a ticket; notify (supervisors, whoever has it, its team, or a person); hand over from the AI; close |
| Safety | Each rule runs at most once per conversation (timed rules once per wait); rule actions don't raise events, so rules can't set each other off; up to 50 rules, 10 conditions and 10 actions each |
| Testing | "Test on recent conversations" checks the last 20 without changing anything |
| Activity log | Kept 90 days |
| Labels | Free text, lower case, up to 10 per customer or conversation; agents edit them in the inbox and on the contact page |
| Later | Webhooks to other systems (an integrations phase); rule order and "stop other rules" |

## Phase 8 defaults (5 December 2026)

Chosen while building Phase 8; the items marked **owner** need you.

| Topic | Default |
|---|---|
| Hosting | **Owner** (decision 19): one Linux VPS, 2 vCPU / 4 GB, in Malaysia or Singapore; any provider, everything runs in Docker |
| Domain | **Owner**: a subdomain such as `chat.mino.ai`; HTTPS is automatic |
| Email | **Owner**: Mailgun SMTP credentials (decision 18) |
| File storage | Cloudflare R2 recommended; on-server storage available |
| Backups | Nightly at 02:30 Malaysia time; 14 daily and 8 weekly kept; off-site copies with rclone; admins warned after 26 hours without one |
| Monitoring | Uptime monitor on `/readyz` (owner signs up for a free one); System status and admin emails built in; Prometheus metrics optional |
| Releases | Version tags build the image; automatic deploy only after it's enabled and each deploy approved |
| Retention | Off (keep until deleted) until an admin chooses a period under Settings → Privacy |
| Data requests | Admins download or delete a customer's data from their contact page |

## Phase 7 defaults (5 December 2026)

Chosen while building Phase 7; change any of them by asking.

| Topic | Default |
|---|---|
| Who sees reports | Admins and supervisors |
| Periods | Last 7 days, last 30 days, this month, or chosen dates (up to a year), in the company's time zone; filter by channel |
| "Answered by AI alone" | Conversations the assistant started and never handed over, out of all it started |
| First reply from a person | From the customer's first message, or from the handover when the assistant answered first; median, around the clock |
| Time to close | From the first message to closing; median |
| Ticket targets in reports | Share of targets that came due in the period and were met (business hours, as in Phase 6) |
| Satisfaction survey | **On**: when a conversation is closed (and someone or the assistant replied), the customer is asked to rate 1–5 in English and Malay; buttons in the website chat, a typed number on WhatsApp (only within the 24-hour window). Accepted for 3 days, once per conversation. Turn off under Settings → Company |
| Satisfied | Ratings of 4 or 5; ratings of 1 or 2 are listed to follow up |
| CSV | Conversations, tickets and people for the chosen period, UTF-8 for Excel; cells that look like formulas are made safe |

## Phase 6 defaults (5 December 2026)

Chosen while building Phase 6; change any of them by asking.

| Topic | Default |
|---|---|
| Numbers | Per company, from #1001 |
| Statuses | Open, Waiting on customer, Resolved, Closed. Resolved tickets close by themselves after 3 days |
| Priorities and targets | Counted in **business hours** (Mon–Fri 10:00–17:00). First reply / solved: Urgent 1 h / 4 h, High 2 h / 8 h, Normal 4 h / 3 days, Low 8 h / 5 days. Admins change them in Settings → Tickets |
| What counts as the first reply | A reply to the customer in the ticket's conversation, a comment, or moving the ticket on (waiting, resolved) |
| Waiting on the customer | Pauses the solve target; the time is added back when the ticket is opened again |
| Alerts | The owner (or the team, if nobody owns it) is told 30 minutes before a target; a missed target is emailed to them and to supervisors and admins |
| Notifications | The bell in the header for tickets and conversations given to you, comments on your tickets, and targets; email only for assignments and missed targets |
| Comments | For the team only; the customer is written to in the conversation |
| Telling the customer | Optional when opening a ticket from a conversation; always when it's resolved. In English and Malay. On WhatsApp only within the 24-hour window |
| Customer lookup | The customer sends "#1001" (or "ticket 1001", "semak tiket #1001") on WhatsApp or the website chat and gets the status at once. Only their own tickets |
| Categories | Admins add them; a suggested set is one click away |

## Phase 5 defaults (5 December 2026)

Chosen while building Phase 5, following decision 16 (routing by question);
change any of them by asking.

| Topic | Default |
|---|---|
| Teams | Admins create teams (Settings → Teams) with a description of their topics; someone can be in several teams. Up to 20 teams |
| Routing | When a customer needs a person, Gemini reads the conversation and picks the team whose description fits, and writes a one-line summary for agents. Not clear (just "hi") or no Gemini: the general queue, and each new message is routed again (up to 5) |
| Automatic assignment | **On** by default: to the team member with the fewest open conversations who is **Available** and has MinoChat open; ties go to whoever waited longest for one. A team with no members can go to anyone |
| Limit per agent | 5 open conversations (1–50, Settings → Teams) |
| Agent status | Available or Away, chosen in the account menu; "online" means MinoChat is open in a browser (checked every 25 s, offline after 90 s) |
| When agents go offline | Their conversations stay with them; supervisors reassign if needed |
| Saved replies | Shared by the whole company; supervisors and admins manage them; `{name}`, `{agent}`, `{company}` filled in |
| Notes | Anyone can add an internal note; customers never see notes |
| Handing back | Any agent can give a conversation back to the AI assistant when it's on for that channel; it answers the customer's next message |
| AI help for agents | "Suggest a reply" drafts from the knowledge base for the agent to edit; "Summarise" writes three lines for whoever picks the conversation up. Both use the free Gemini key |

## Phase 4 (5 December 2026)

| Topic | Decision |
|---|---|
| AI provider | Google Gemini, **free tier only** (owner) |
| Models | `gemini-3.5-flash-lite` for answers (Google retired `gemini-2.5-flash` for new users), `gemini-embedding-001` at 768 dimensions for search; both can be changed in Settings → AI assistant |
| Knowledge for now | Fictional Mino.AI sample content (owner); clearly marked "(sample)" so it's easy to remove |
| When the assistant answers | New conversations on the channels it's switched on for; off by default |
| When it hands over | Not in the knowledge base, customer asks for a person, complaint, needs staff, attachment, or Gemini unavailable |
| Relevance cut-off | Sources below 55 % similarity are not given to the model (tuned with real Gemini: related questions score about 60–70 %) |
| Who manages knowledge | Admins and supervisors; only admins change the Gemini key and switch the assistant on |
| Free-tier privacy | Google may use free-tier prompts to improve its products: fine for fictional data; review before real customer data |

## Phase 3 (4 December 2026)

| Topic | Decision |
|---|---|
| Where integration settings live | **In the database**, secrets encrypted with `APP_SECRET_KEY`; admins manage them in Settings → Integrations (owner agreed) |
| What stays in the environment | `DATABASE_URL`, `REDIS_URL`, `APP_SECRET_KEY`, SMTP (Mailgun) and S3 settings |
| Testing WhatsApp | Built-in simulator first (owner agreed); Meta's free test number when the Meta account is ready |
| Graph API version | Setting per connection, default v23.0; check the current version in the Meta app dashboard |
| Failed sends | Temporary problems retried for about 8 minutes; then marked failed with Meta's reason and a "Try again" button |
| After 24 hours | Only approved templates, as WhatsApp requires |

## Phase 2 defaults (4 December 2026)

Chosen while building Phase 2; change any of them by asking.

| Topic | Default |
|---|---|
| Who sees conversations | Everyone sees every conversation |
| Taking conversations | Agents take unassigned ones and let go of their own; supervisors and admins assign anyone |
| Replying | Replying to an unassigned conversation assigns it to the person replying |
| After closing | The customer's next message starts a new conversation |
| Away message | Sent outside business hours, at most once every 12 hours per conversation |
| Widget websites | Any website until admins list them under Settings → Website chat |
| Widget details | Name and email are optional |

## 4 December 2026

| # | Topic | Decision | Status |
|---|---|---|---|
| 1 | CI | Keep GitHub Actions on supported versions | Done |
| 2 | Company | Name **Mino.AI**, time zone **Asia/Kuala_Lumpur**; editable by admins under Settings | Done |
| 3 | Default time zone | Asia/Kuala_Lumpur | Done |
| 4 | Devices | People can see where they're logged in, log out one device, or all others | Done |
| 5 | Passwords | Refuse passwords found in data breaches (Have I Been Pwned, k-anonymity) | Done |
| 6 | Email design | Branded HTML email in Phase 8; plain text until then | Later |
| 7 | Language | English first; Bahasa Melayu as an option later | Later |
| 8 | Two-step login | **Required for everyone**; it can be moved to a new phone but not turned off | Done |
| 9 | Password rules | At least 12 characters, no expiry | Done |
| 10 | Sessions | A login lasts **12 hours**, with no separate idle timeout, and survives closing the browser | Done |
| 11 | Tenancy | One company for now; the schema already supports more | Done |
| 12 | First channel | Website chat widget in Phase 2, WhatsApp in Phase 3 | Done (widget) |
| 13 | Widget website | Domain to be decided later | Open |
| 14 | Widget pre-chat form | Name and email optional | Done |
| 15 | Business hours | Monday to Friday, 10:00 to 17:00 (Malaysia time) | Done; drives the widget's online status and away message |
| 16 | Routing | Conversations are assigned **automatically according to the customer's question** (AI classifies the topic, then routes to the matching team, least busy agent first) | Done (Phase 5) |
| 17 | WhatsApp testing | Start with Meta's free test number, which needs no business verification; verification is needed before going live | Phase 3 |
| 18 | Email provider | **Mailgun** over SMTP (settings in `.env.example`) | Configure at go-live |
| 19 | Hosting | Not decided. Claude and ChatGPT can't host a server application; a VPS or cloud host is needed | Open: deploy kit ready (docs/DEPLOY.md) |
| 20 | AI provider | **Google Gemini, free tier** to start | Phase 4 |
| 21 | Knowledge base | Owner is collecting FAQs, policies and product information | In progress |
| 22 | Trying it locally | Owner will run it on their own computer | Pending |

### Notes

**Routing by question (16).** This needs teams (for example Sales, Billing,
Technical support) with agents assigned to them, and topics mapped to teams.
The AI classifies each new conversation's first messages into a topic; if it
isn't confident, the conversation goes to a general queue. Built in Phase 5,
after the AI assistant (Phase 4).

**Gemini free tier (20).** Fine for development and testing. Before real
customers use it, check two things: Google may use free-tier prompts to improve
its products, which matters for customer data under PDPA; and the free tier has
low request limits. Moving to the paid tier is a setting change, not a rewrite.

**WhatsApp testing (17).** A Meta developer account and app give a test phone
number and up to five verified recipient numbers, free. Meta must reach our
webhook over public HTTPS, so local testing uses a tunnel (for example
Cloudflare Tunnel or ngrok). Business verification raises the limits, enables
the company display name and is required for production.
