# Going live

MinoChat runs on one Linux server with Docker. Everything it needs is in
`deploy/production/`: the app, a background worker, PostgreSQL, Redis,
Caddy (automatic HTTPS) and nightly backups.

## 1. Decide (owner)

| Decision | Recommendation |
|---|---|
| **Server** | A VPS with 2 vCPU, 4 GB RAM, 80 GB disk, Ubuntu 24.04, in **Malaysia or Singapore** (low latency for Malaysian customers). Any provider works: for example AWS Lightsail, DigitalOcean, Vultr, Linode, or a Malaysian host. Load tests (below) show this is plenty to start. |
| **Domain** | A subdomain for the app, such as `chat.mino.ai`, with an A record pointing at the server. The website widget then loads from it. |
| **File storage** | Cloudflare R2 (S3-compatible, no download fees) for WhatsApp attachments; or files on the server with the `storage` profile (then back up its volume too). |
| **Off-site backups** | A second provider/bucket for backup copies (R2, Backblaze B2, S3). |
| **Email** | Mailgun SMTP (decision 18): verify the sending domain (`mg.mino.ai`) and create SMTP credentials. |
| **Gemini** | The free tier lets Google use prompts to improve its products. Before real customers chat, move to the paid tier (a billing setting on the same key) or accept that in your privacy notice. |
| **WhatsApp** | A verified Meta Business account and a real number (see `docs/WHATSAPP.md`). |

## 2. Prepare the server

```bash
# as root on a fresh Ubuntu server
apt-get update && apt-get install -y docker.io docker-compose-v2 ufw
ufw allow OpenSSH && ufw allow 80 && ufw allow 443 && ufw --force enable
mkdir -p /opt/minochat && cd /opt/minochat
# copy deploy/production/* here (git clone, or scp)
cp .env.production.example .env && chmod 600 .env
nano .env   # fill in every value; generate secrets with openssl as noted
```

If the image is private on GitHub, log in once:
`echo <token with read:packages> | docker login ghcr.io -u <user> --password-stdin`.

## 3. Start it

```bash
./deploy.sh                       # pulls the image, migrates, starts, checks https://DOMAIN/readyz
docker compose run --rm app create-admin -org "Mino.AI" -name "Your Name" -email you@mino.ai
```

Open the printed link, set the password and two-step login. Then, in the app:

1. **Settings → Company**: name, time zone, business hours.
2. **Settings → Website chat**: list the websites allowed to show the chat,
   then add the embed code to the website.
3. **Settings → Integrations**: connect WhatsApp; set the webhook in Meta to
   `https://DOMAIN/webhooks/whatsapp/<id>` with the verify token shown.
4. **Settings → AI assistant**: Gemini key, knowledge base, switch it on.
5. **Settings → Privacy**: retention period and privacy notice link.
6. **Users**: invite the team; **Settings → Teams** for routing.

## 4. Backups (check them)

- The `backup` service dumps the database every night at `BACKUP_AT` into
  `./backups` (14 daily + 8 weekly kept) and records each run; **System
  status** shows the last one and admins are emailed if backups stop.
- Copy them off the server: set `RCLONE_CONFIG_OFFSITE_*` in `.env`, then
  `docker compose --profile offsite up -d`.
- Run one now: `docker compose run --rm backup now`.
- **Practise a restore** before you need it (see `docs/RUNBOOK.md`). It was
  tested during development: data changed after a backup was rolled back
  exactly, and the app came back healthy.

## 5. Monitoring

- **Uptime:** point a free uptime monitor (UptimeRobot, Better Stack,
  Healthchecks.io) at `https://DOMAIN/readyz` every minute; it returns 503
  when PostgreSQL or Redis is down.
- **Inside MinoChat:** System status (admins) shows services, the last
  backup, failed and stuck background jobs; admins get a notification and an
  email once a day while something is wrong.
- **Metrics (optional):** set `METRICS_TOKEN`, and run a metrics agent on
  the server (for example Grafana Alloy sending to Grafana Cloud's free tier,
  or Prometheus) that scrapes `http://127.0.0.1:8080/metrics` with
  `Authorization: Bearer <token>`. Port 8080 is open to the server itself
  only, and Caddy does not expose `/metrics` publicly. Useful: `minochat_http_request_duration_seconds`,
  `minochat_jobs{state="available"}`, `minochat_backup_age_seconds`,
  `minochat_live_streams`, `minochat_open_conversations`.
- **Logs:** JSON on stdout, kept by Docker (5 × 20 MB per service):
  `docker compose logs -f app worker`.

## 6. Updates (deploy pipeline)

- CI runs on every push: tests, lint, generated code, migrations up/down,
  `govulncheck`, and a Docker build.
- **Release:** `git tag v1.0.0 && git push origin v1.0.0` builds the image and
  publishes `ghcr.io/wsbkhairulazryy/minochat:v1.0.0` (and `latest`).
- **Deploy by hand:** on the server,
  `MINOCHAT_IMAGE=ghcr.io/wsbkhairulazryy/minochat:v1.0.0 ./deploy.sh`.
- **Deploy automatically:** in GitHub, create the environment `production`
  (add yourself as required reviewer), with secrets `DEPLOY_HOST`,
  `DEPLOY_USER`, `DEPLOY_SSH_KEY` (and `DEPLOY_KNOWN_HOSTS`), and set the
  repository variable `DEPLOY_ENABLED=true`. Each tag then deploys after
  your approval. Migrations run before the new version starts; they're
  written to work with the version before them.
- **Roll back:** deploy the previous tag. If a migration must be undone too,
  restore the backup taken before the update.

## 7. Load test results

`go run ./cmd/loadtest` simulates website visitors: each keeps a live-update
stream open and sends 5 messages with pauses, reloading the thread like the
widget. Run against a test copy (it creates conversations), with
`TRUST_PROXY_HEADERS=true` so made-up visitor addresses count separately.

Measured on 5 December 2026 on a 4-vCPU development machine also running
PostgreSQL, Redis and the load generator (no AI replies):

| Visitors at once | Requests | Errors | Send message p95 | Load thread p95 |
|---|---|---|---|---|
| 300 | 3,300 in 39 s | 0 | 91 ms | 58 ms |
| 1,000 | 11,000 in 49 s | 0 | 71 ms | 28 ms |

All 1,000 live streams stayed open. With the AI assistant on, the limit is
Gemini's own rate limit (the free tier's is low), not MinoChat.

## Go-live checklist

- [ ] DNS for `DOMAIN` points at the server; HTTPS works.
- [ ] `.env` complete; `APP_SECRET_KEY` new and stored safely outside the server.
- [ ] Mailgun domain verified; an invitation email arrives.
- [ ] Off-site backup copies running; one restore practised.
- [ ] Uptime monitor on `/readyz`; an admin receives the alert emails.
- [ ] Website list set under Settings → Website chat; widget added to the site.
- [ ] WhatsApp webhook verified by Meta; a test message goes both ways.
- [ ] Gemini on the paid tier, or the privacy notice covers the free tier.
- [ ] Privacy notice link and retention period set (Settings → Privacy).
- [ ] Every user has logged in and set up two-step login.
