#!/usr/bin/env bash
# Versioned MySQL migrations. Connection settings are supplied by the caller.
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
MIGRATIONS_DIR="${EZPAY_MIGRATIONS_DIR:-$SCRIPT_DIR/migrations}"
DB_HOST="${DB_HOST:-127.0.0.1}"
DB_PORT="${DB_PORT:-3306}"
DB_USER="${DB_USER:-ezpay}"
DB_NAME="${DB_NAME:-ezpay}"
MYSQL_BIN="${MYSQL_BIN:-mysql}"
MYSQLDUMP_BIN="${MYSQLDUMP_BIN:-mysqldump}"
export MYSQL_PWD="${DB_PASS:-${MYSQL_PWD:-}}"

connection=(--user="$DB_USER" --default-character-set=utf8mb4)
if [[ -n "${DB_SOCKET:-}" ]]; then
    connection+=(--protocol=SOCKET --socket="$DB_SOCKET")
else
    connection+=(--protocol=TCP --host="$DB_HOST" --port="$DB_PORT")
fi

mysql_exec() {
    "$MYSQL_BIN" "${connection[@]}" --batch --skip-column-names "$DB_NAME" "$@"
}

init_migrations_table() {
    mysql_exec <<'SQL'
CREATE TABLE IF NOT EXISTS database_migrations (
  id bigint unsigned NOT NULL AUTO_INCREMENT PRIMARY KEY,
  version varchar(50) NOT NULL UNIQUE,
  description varchar(200) NOT NULL,
  script_name varchar(100) NOT NULL,
  checksum varchar(64) DEFAULT NULL,
  executed_at datetime(3) NOT NULL DEFAULT CURRENT_TIMESTAMP(3),
  execution_time int DEFAULT 0,
  status enum('SUCCESS','FAILED','ROLLBACK') NOT NULL DEFAULT 'SUCCESS',
  error_message text
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_unicode_ci;
SQL
}

pending=()
output_file=""
scan_pending_migrations() {
    local file filename version applied checksum stored_checksum
    [[ -d "$MIGRATIONS_DIR" ]] || { echo "Missing migrations directory: $MIGRATIONS_DIR" >&2; return 1; }
    pending=()
    for file in "$MIGRATIONS_DIR"/V[0-9]*__*.sql; do
        [[ -f "$file" ]] || continue
        filename="$(basename "$file")"
        [[ "$filename" =~ ^(V[0-9]{3})__[a-zA-Z0-9_]+\.sql$ ]] || { echo "Invalid migration filename: $filename" >&2; return 1; }
        version="${BASH_REMATCH[1]}"
        applied="$(mysql_exec -e "SELECT COUNT(*) FROM database_migrations WHERE version='$version' AND status='SUCCESS'")"
        if [[ "$applied" == 0 ]]; then
            pending+=("$file")
        else
            checksum="$(sha256sum "$file")"
            checksum="${checksum%% *}"
            stored_checksum="$(mysql_exec -e "SELECT COALESCE(checksum, '') FROM database_migrations WHERE version='$version'")"
            if [[ -n "$stored_checksum" && "$stored_checksum" != "$checksum" ]]; then
                echo "Checksum mismatch for applied migration: $filename" >&2
                return 1
            fi
        fi
    done
}

show_status() {
    mysql_exec -e "SELECT COALESCE(MAX(version), 'V000') AS version FROM database_migrations WHERE status='SUCCESS'"
    scan_pending_migrations
    echo "Pending migrations: ${#pending[@]}"
    for file in "${pending[@]}"; do basename "$file"; done
}

record_migration() {
    local status="$1" error_hex="$2"
    mysql_exec -e "INSERT INTO database_migrations
      (version, description, script_name, checksum, execution_time, status, error_message)
      VALUES ('$version', '$description', '$filename', '$checksum', $elapsed, '$status', CONVERT(X'$error_hex' USING utf8mb4))
      ON DUPLICATE KEY UPDATE description=VALUES(description), script_name=VALUES(script_name),
      checksum=VALUES(checksum), executed_at=CURRENT_TIMESTAMP(3), execution_time=VALUES(execution_time),
      status=VALUES(status), error_message=VALUES(error_message)"
}

run_migrations() {
    scan_pending_migrations
    if [[ ${#pending[@]} == 0 ]]; then echo 'No pending migrations.'; return; fi
    printf '%s\n' "${pending[@]}"
    if [[ "${2:-}" != --yes ]]; then
        local reply
        read -r -p 'Apply these migrations after backing up the database? [y/N] ' reply
        [[ "$reply" =~ ^[Yy]$ ]] || { echo 'Cancelled.'; return; }
    fi

    local backup_dir backup_file
    backup_dir="${EZPAY_BACKUP_DIR:-$PWD}"
    mkdir -p "$backup_dir"
    backup_file="$(mktemp "$backup_dir/ezpay-backup-XXXXXXXX.sql")"
    "$MYSQLDUMP_BIN" "${connection[@]}" --single-transaction --routines --triggers --no-tablespaces "$DB_NAME" > "$backup_file"
    echo "Backup: $backup_file"

    local file filename version description checksum start elapsed error_hex
    output_file="$(mktemp)"
    trap 'rm -f "$output_file"' EXIT
    for file in "${pending[@]}"; do
        filename="$(basename "$file")"
        version="${filename%%__*}"
        description="${filename#*__}"
        description="${description%.sql}"
        checksum="$(sha256sum "$file")"
        checksum="${checksum%% *}"
        start="$(date +%s)"
        echo "Applying $filename"
        if mysql_exec < "$file" > "$output_file" 2>&1; then
            elapsed=$(( ($(date +%s) - start) * 1000 ))
            record_migration SUCCESS ''
            cat "$output_file"
        else
            elapsed=$(( ($(date +%s) - start) * 1000 ))
            error_hex="$(od -An -v -tx1 "$output_file" | tr -d ' \n')"
            record_migration FAILED "$error_hex"
            cat "$output_file" >&2
            echo "Migration failed: $filename. Backup: $backup_file" >&2
            return 1
        fi
    done
    echo 'Migrations completed.'
}

case "${1:-migrate}" in
    migrate|up) init_migrations_table; run_migrations "${1:-migrate}" "${2:-}" ;;
    status) init_migrations_table; show_status ;;
    history) init_migrations_table; mysql_exec -e 'SELECT version, description, executed_at, execution_time, status FROM database_migrations ORDER BY version' ;;
    help|-h|--help)
        echo 'Usage: db/migrate.sh [migrate|up|status|history|help] [--yes]'
        echo 'Connection: DB_HOST DB_PORT DB_USER DB_PASS DB_NAME or DB_SOCKET.'
        echo 'Optional: MYSQL_BIN MYSQLDUMP_BIN EZPAY_BACKUP_DIR.'
        ;;
    *) echo "Unknown command: $1" >&2; exit 1 ;;
esac
