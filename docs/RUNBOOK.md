# Runbook

Commands run in `/opt/minochat` on the server.

## Something is down

1. `docker compose ps` — is every service `Up` (app `healthy`)?
2. `curl -s https://DOMAIN/readyz` — `{"status":"ok"}`, or which dependency is down.
3. `docker compose logs --tail=200 app worker` — errors are `"level":"ERROR"`.
4. Restart one service: `docker compose restart app` (or `worker`, `postgres`...).
5. Disk full? `df -h`; old backups in `./backups` and Docker images
   (`docker image prune`) are the usual culprits.

## Admins were told backups stopped

- `docker compose logs --tail=50 backup` shows why.
- Run one by hand: `docker compose run --rm backup now`.
- System status shows the new one; the alert clears within 5 minutes.

## Background jobs failed or are stuck

- System status shows failed jobs in the last day and the oldest waiting job.
- Stuck: is the worker running? `docker compose ps worker`, then
  `docker compose restart worker`.
- Failed: `docker compose logs worker | grep -i error`. WhatsApp sends that
  failed show in the conversation with a "Try again" button.

## Restore a backup

This replaces the current database: everything since the backup is lost.

```bash
ls -lh backups/
./restore.sh backups/minochat-20261205-0230.dump   # asks you to type RESTORE
```

It stops the app and worker, restores, applies migrations and starts them
again. The backups recorded after that one disappear from System status
(they were recorded in the database you replaced); run
`docker compose run --rm backup now` afterwards.

From an off-site copy: download the file into `./backups` first.

## Move to a new server

1. On the old one: `docker compose run --rm backup now`, copy the newest
   dump, `.env`, and (with the `storage` profile) the storage volume.
2. On the new one: set it up as in `docs/DEPLOY.md`, same `.env`
   (**the same `APP_SECRET_KEY`**, or two-step login and saved keys stop working).
3. `./deploy.sh`, then `./restore.sh backups/<the dump>`.
4. Point DNS at the new server.

## Someone lost their phone (two-step login)

An admin: Users → the person → Reset two-step login. They set it up again
at their next login. Recovery codes also work once each.

## Rotate secrets

- Database password: change it in PostgreSQL (`ALTER USER minochat PASSWORD '...'`)
  and in `.env`, then `./deploy.sh`.
- `METRICS_TOKEN`, SMTP password: change `.env`, then `./deploy.sh`.
- WhatsApp token, Gemini key: in Settings → Integrations / AI assistant.
- `APP_SECRET_KEY`: don't. It decrypts two-step login secrets and saved keys.
