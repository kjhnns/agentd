#!/usr/bin/env bash
# Regression test for fuel-backup-stage. It runs the REAL script, unchanged, as a fake root
# inside a bubblewrap sandbox whose /var/lib/fuel, /var/lib/fuel-backup and /etc/fuel are
# scratch directories. Needs bwrap, sqlite3, rsync.   usage: deploy/fuel-backup-stage.test.sh
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
T=$(mktemp -d)
trap 'chmod -R u+rwX "$T" 2>/dev/null; rm -rf "$T"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
mkdir -p "$T/fuel/accounts-root/accounts/ac_a/photos" "$T/fuel/accounts-root/accounts/ac_a/backups" \
         "$T/fuel/accounts-root/accounts/ac_b" "$T/backup" "$T/etc" "$T/bin"
sqlite3 "$T/fuel/accounts-root/accounts.sqlite" "PRAGMA journal_mode=WAL; CREATE TABLE accounts(id); INSERT INTO accounts VALUES('ac_a'),('ac_b');" >/dev/null
sqlite3 "$T/fuel/accounts-root/accounts/ac_a/fuel.sqlite" "PRAGMA journal_mode=WAL; CREATE TABLE food_rows(x); INSERT INTO food_rows VALUES(1),(2),(3);" >/dev/null
sqlite3 "$T/fuel/accounts-root/accounts/ac_b/fuel.sqlite" "CREATE TABLE food_rows(x); INSERT INTO food_rows VALUES(1);" >/dev/null
sqlite3 "$T/fuel/accounts-root/accounts/ac_a/backups/old.sqlite" "CREATE TABLE t(x);" >/dev/null
echo photo > "$T/fuel/accounts-root/accounts/ac_a/photos/p1.jpg"
: > "$T/fuel/accounts-root/owner.lock"
echo 'listen = "x"' > "$T/etc/config.toml"
run() {  # run [extra PATH dir] -- args...   (fake root; the three directories are scratch)
  local extra=""; if [ "$1" != "--" ]; then extra="$1:"; shift; fi; shift
  bwrap --unshare-user --uid 0 --gid 0 --ro-bind / / --dev /dev --tmpfs /tmp \
    --bind "$T/fuel" /var/lib/fuel --bind "$T/backup" /var/lib/fuel-backup --bind "$T/etc" /etc/fuel \
    --ro-bind "$T/bin" /mnt --setenv PATH "${extra}/usr/local/bin:/usr/bin:/bin" \
    bash "$HERE/fuel-backup-stage" "$@"
}
C="$T/backup/current"

# 1. an argument is refused and nothing is written
if run -- /tmp/elsewhere 2>/dev/null; then fail "an argument was accepted"; fi
[ ! -e "$C" ] || fail "a refused run wrote a copy"

# 2. a normal run: registry, both stores, the photo, the config; no sidecars, no in-account backups, no lock file
run -- || fail "the normal run failed"
[ "$(sqlite3 "$C/accounts/ac_a/fuel.sqlite" 'SELECT count(*) FROM food_rows')" = 3 ] || fail "store ac_a"
[ "$(sqlite3 "$C/accounts/ac_b/fuel.sqlite" 'SELECT count(*) FROM food_rows')" = 1 ] || fail "store ac_b"
[ "$(sqlite3 "$C/accounts.sqlite" 'SELECT count(*) FROM accounts')" = 2 ] || fail "registry"
[ -f "$C/accounts/ac_a/photos/p1.jpg" ] && [ -f "$C/fueld-config.toml" ] || fail "files missing"
[ -z "$(find "$C" -name '*-wal' -o -name '*-shm' -o -name owner.lock -o -name backups)" ] || fail "excluded files are in the copy"

# 3. a deleted account leaves the copy on the next run
chmod -R u+rwX "$T/fuel"; rm -rf "$T/fuel/accounts-root/accounts/ac_b"
run -- || fail "the run after an account deletion failed"
[ ! -e "$C/accounts/ac_b" ] || fail "the deleted account is still in the copy"

# 4. a failing file copy fails the run and the last good copy stays (set -e is off in the function)
echo photo2 > "$T/fuel/accounts-root/accounts/ac_a/photos/p2.jpg"
printf '#!/bin/sh\nexit 23\n' > "$T/bin/rsync"; chmod +x "$T/bin/rsync"
if run /mnt -- 2>/dev/null; then fail "a failed rsync was reported as success"; fi
[ -f "$C/accounts/ac_a/photos/p1.jpg" ] && [ ! -e "$C/accounts/ac_a/photos/p2.jpg" ] || fail "the last good copy was replaced"

# 5. a failing database copy fails the run too
rm -f "$T/bin/rsync"; printf '#!/bin/sh\nexit 1\n' > "$T/bin/sqlite3"; chmod +x "$T/bin/sqlite3"
if run /mnt -- 2>/dev/null; then fail "a failed sqlite3 was reported as success"; fi
rm -f "$T/bin/sqlite3"

# 6. a reader with the shared lock blocks the run
( flock -s 8; if run -- 2>/dev/null; then exit 1; fi ) 8< "$T/backup/.lock" || fail "the run ignored the shared lock"
run -- || fail "the run after the reader left failed"
[ -f "$C/accounts/ac_a/photos/p2.jpg" ] || fail "the new photo is missing after a good run"
echo "fuel-backup-stage: all checks passed"
