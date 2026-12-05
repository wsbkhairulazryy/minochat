#!/bin/bash
# Nightly PostgreSQL backup for MinoChat (runs in the "backup" service).
#   - pg_dump in custom format to /backups, checked with pg_restore --list
#   - each run recorded in the backup_runs table (System status shows it)
#   - keeps KEEP_DAILY days of backups, plus Sunday backups for KEEP_WEEKLY weeks
# Run once now: docker compose run --rm backup now
set -uo pipefail

run_backup() {
	local stamp file size note ok
	stamp=$(date +%Y%m%d-%H%M)
	file="/backups/minochat-${stamp}.dump"
	ok=false
	note=""
	if pg_dump --format=custom --compress=6 --no-owner --file="${file}.part" \
		&& pg_restore --list "${file}.part" >/dev/null; then
		mv "${file}.part" "$file"
		ok=true
		size=$(stat -c %s "$file")
		echo "backup ok: $file ($size bytes)"
	else
		rm -f "${file}.part"
		size=0
		note="pg_dump or verification failed"
		echo "backup FAILED" >&2
	fi
	psql -v ON_ERROR_STOP=1 -q -c "INSERT INTO backup_runs (ok, size_bytes, file, note) VALUES ($ok, $size, '$(basename "$file")', '$note')" \
		|| echo "could not record the backup run" >&2
	prune
}

prune() {
	local f age dow
	for f in /backups/minochat-*.dump; do
		[ -e "$f" ] || continue
		age=$(( ( $(date +%s) - $(stat -c %Y "$f") ) / 86400 ))
		dow=$(date -d "@$(stat -c %Y "$f")" +%u)
		if [ "$age" -ge "$KEEP_DAILY" ] && { [ "$dow" != 7 ] || [ "$age" -ge $(( KEEP_WEEKLY * 7 )) ]; }; then
			echo "removing old backup $f"
			rm -f "$f"
		fi
	done
}

if [ "${1:-}" = "now" ]; then
	run_backup
	exit 0
fi

echo "backups run daily at ${BACKUP_AT} (${TZ})"
while true; do
	now=$(date +%s)
	next=$(date -d "today ${BACKUP_AT}" +%s)
	[ "$next" -le "$now" ] && next=$(date -d "tomorrow ${BACKUP_AT}" +%s)
	sleep $(( next - now ))
	run_backup
done
