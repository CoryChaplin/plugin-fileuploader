#!/usr/bin/env bash
# Show what is known about an uploaded file from its URL, upload id or sha256:
# how many times the same file was uploaded, from how many IPs, and where it
# sits on disk. Prints the command that blocks the file.
#
# Usage: upload-info.sh [--block|--unblock [--yes]] <url|id|sha256> [database] [storage-path]
#        upload-info.sh --list [database]
#
#   --block    add the file to the blocklist and unpublish the copies online
#   --unblock  allow the file again, and never block it automatically
#   --yes      do not ask for confirmation
#   --list     show the 30 latest blocklist entries
#
#   database      defaults to $FILEUPLOADER_DB, then ./uploads.db
#   storage-path  defaults to $FILEUPLOADER_STORAGE, then ./uploads
#   $FILEUPLOADER_SHARD_LAYERS must match Storage.ShardLayers (default 6)
#
# Only --block and --unblock write to the database, and the running server sees
# the change at once. Only sqlite3 is supported.

set -euo pipefail

usage() {
	sed -n '2,19p' "$0" | sed 's/^# \{0,1\}//'
	exit 1
}

die() {
	echo "$*" >&2
	exit 1
}

ACTION=info
YES=0
while [ $# -gt 0 ]; do
	case $1 in
	--block) ACTION=block ;;
	--unblock) ACTION=unblock ;;
	--list) ACTION=list ;;
	-y | --yes) YES=1 ;;
	-h | --help) usage ;;
	-*) die "unknown option: $1" ;;
	*) break ;;
	esac
	shift
done
if [ "$ACTION" = list ]; then
	set -- "" "$@" # no file argument: the database comes first
else
	[ $# -ge 1 ] || usage
fi

DB=${2:-${FILEUPLOADER_DB:-./uploads.db}}
STORAGE=${3:-${FILEUPLOADER_STORAGE:-./uploads}}
SHARD_LAYERS=${FILEUPLOADER_SHARD_LAYERS:-6}

command -v sqlite3 >/dev/null || die "sqlite3 is not installed"
[ -f "$DB" ] || die "database not found: $DB"

q() {
	sqlite3 -readonly -cmd '.timeout 5000' -separator '|' "$DB" "$1"
}

has_blocklist=$(q "SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'blocked_hashes';")
if [ "$has_blocklist" = 0 ] && [ "$ACTION" != info ]; then
	die "no blocked_hashes table in $DB: update and start the server first"
fi

if [ "$ACTION" = list ]; then
	q "SELECT datetime(created_at, 'unixepoch'),
	          CASE WHEN blocked THEN 'blocked' ELSE 'allowed' END,
	          source, lower(hex(sha256sum))
	   FROM blocked_hashes ORDER BY created_at DESC LIMIT 30;" | tr '|' ' '
	exit 0
fi

input=$(printf '%s' "$1" | tr 'A-F' 'a-f')
id=""
hash=""
if [[ $input =~ ^[0-9a-f]{64}$ ]]; then
	hash=$input
else
	# https://host/files/<id>/name.jpg?raw=1 -> <id>
	id=${input%%[?#]*}
	id=${id##*/files/}
	id=${id%%/*}
	[[ $id =~ ^[0-9a-f]{32}$ ]] || die "no upload id or sha256 found in: $1"
fi

if [ -n "$id" ]; then
	row=$(q "SELECT COALESCE(lower(hex(sha256sum)), ''),
	                datetime(created_at, 'unixepoch'),
	                COALESCE(uploader_ip, ''),
	                COALESCE(jwt_account, ''),
	                deleted,
	                COALESCE(datetime(expires_at, 'unixepoch'), ''),
	                COALESCE(category, ''),
	                COALESCE(expires_at, '')
	         FROM uploads WHERE id = '$id';")
	[ -n "$row" ] || die "upload $id not found in $DB"

	IFS='|' read -r hash created ip account deleted expires category expires_unix <<<"$row"

	echo "Upload $id"
	echo "  sent:      $created UTC from ${ip:-?}${account:+ (account $account)}"
	echo "  expires:   ${expires:-?} UTC"
	if [ "$deleted" = 1 ]; then
		status=deleted
	elif [ -n "$expires_unix" ] && [ "$expires_unix" -le "$(date +%s)" ]; then
		status="expired, not purged yet"
	else
		status=online
	fi
	echo "  status:    $status"
	[ -n "$category" ] && echo "  category:  $category"

	if [ -z "$hash" ]; then
		echo
		echo "The upload was never completed, so the file has no hash."
		exit 0
	fi
	echo
fi

IFS='|' read -r total online ips first last <<<"$(q "
	SELECT COUNT(*),
	       COALESCE(SUM(deleted = 0 AND (expires_at IS NULL OR expires_at > strftime('%s', 'now'))), 0),
	       COUNT(DISTINCT uploader_ip),
	       datetime(MIN(created_at), 'unixepoch'), datetime(MAX(created_at), 'unixepoch')
	FROM uploads WHERE sha256sum = x'$hash';")"

echo "File $hash (all uploads, expired included)"
echo "  uploads:   $total ($online online)"
if [ "$has_blocklist" != 0 ]; then
	listed=$(q "SELECT CASE WHEN blocked THEN 'blocked' ELSE 'allowed' END
	                   || ' (' || source || ', ' || datetime(created_at, 'unixepoch') || ' UTC)'
	            FROM blocked_hashes WHERE sha256sum = x'$hash';")
	echo "  blocklist: ${listed:-not listed}"
fi
if [ "$total" -gt 0 ]; then
	echo "  IPs:       $ips"
	echo "  period:    $first -> $last UTC"
	echo
	echo "  top IPs:"
	q "SELECT COUNT(*), uploader_ip FROM uploads WHERE sha256sum = x'$hash'
	   GROUP BY uploader_ip ORDER BY COUNT(*) DESC LIMIT 5;" |
		while IFS='|' read -r n addr; do
			printf '    %6s  %s\n' "$n" "${addr:-?}"
		done
fi
echo

shards=""
for ((i = 0; i < SHARD_LAYERS; i++)); do
	shards+="${hash:i:1}/"
done
path="$STORAGE/complete/$shards$hash.bin"
if [ ! -f "$path" ]; then
	# categories with a StoragePrefix keep files under <storage>/<prefix>/complete
	for candidate in "$STORAGE"/*/complete/"$shards$hash.bin"; do
		[ -f "$candidate" ] && path=$candidate && break
	done
fi
echo "On disk"
if [ -f "$path" ]; then
	echo "  $path"
	echo "  $(stat -c %s "$path") bytes$(command -v file >/dev/null && printf ', %s' "$(file -b --mime-type "$path")")"
else
	echo "  not found at $path"
	echo "  (already removed, or stored under a category StoragePrefix)"
fi
echo

if [ "$ACTION" = info ]; then
	echo "To block it and unpublish the $online online copies:"
	echo "  $0 --block $hash"
	exit 0
fi

# ---------------------------------------------------------------------------
# --block, --unblock

if [ "$YES" = 0 ]; then
	if [ "$ACTION" = block ]; then
		question="Block $hash and unpublish its $online online copies?"
	else
		question="Allow $hash again?"
	fi
	read -r -p "$question [y/N] " answer
	[[ $answer == [yY]* ]] || die "cancelled"
fi

w() {
	sqlite3 -cmd '.timeout 5000' "$DB" "$1"
}

blocked=1
[ "$ACTION" = unblock ] && blocked=0
w "INSERT OR REPLACE INTO blocked_hashes(sha256sum, created_at, blocked, source)
   VALUES (x'$hash', strftime('%s', 'now'), $blocked, 'manual');"

if [ "$ACTION" = unblock ]; then
	# copies already expired by the block are not restored
	echo "Allowed: new uploads of this file are accepted"
	exit 0
fi

# Expiring rather than setting deleted = 1 lets the expirer remove the .bin
# and .info files too.
changed=$(w "UPDATE uploads SET expires_at = strftime('%s', 'now')
	WHERE deleted = 0 AND sha256sum = x'$hash'
	  AND (expires_at IS NULL OR expires_at > strftime('%s', 'now'));
	SELECT changes();")
echo "Blocked, unpublished $changed online copies"
