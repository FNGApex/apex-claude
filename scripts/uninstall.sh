#!/bin/sh
# uninstall.sh -- remove what install.sh put on this machine. POSIX sh; Windows counterpart: uninstall.ps1.
# Only what apex owns goes: skill folders with the .apex-installed mark across the four ACP roots,
# ApexCode.app if marked, and the binary and manifest. Safe to run twice.
# Options: --prefix DIR, --config-dir DIR, --app-dir DIR.

here=$(cd "$(dirname "$0")" && pwd) || exit 1
APEX_CONF=$here/workflows.conf
. "$here/apex-install-common.sh"

PREFIX= CONFIG_DIR= APP_DIR= PURGE_STORE=0
while [ $# -gt 0 ]; do
  case $1 in
    --prefix | --config-dir | --app-dir)
      [ $# -ge 2 ] || { echo "error: $1 needs a value" >&2; exit 64; }
      case $1 in --prefix) PREFIX=$2 ;; --config-dir) CONFIG_DIR=$2 ;; --app-dir) APP_DIR=$2 ;; esac
      shift
      ;;
    --purge-store) PURGE_STORE=1 ;;
    --yes | --non-interactive) ;;
    -h | --help) sed -n '2,5p' "$0" | sed 's/^# \{0,1\}//'; exit 0 ;;
    *) echo "error: unknown option $1" >&2; exit 64 ;;
  esac
  shift
done

[ -n "$HOME" ] || die 64 "HOME is not set"
MANIFEST=${XDG_CONFIG_HOME:-$HOME/.config}/apex/manifest
[ -n "$CONFIG_DIR" ] || CONFIG_DIR=$(mf_get config)
apex_resolve_env
PREFIX=${PREFIX:-$HOME/.local/bin}
OLD_BIN=$(mf_get bin)
OLD_APP=$(mf_get app)
EXPLICIT_APP=
[ -z "$APP_DIR" ] || EXPLICIT_APP=$APP_DIR/ApexCode.app

# Refuse before removing anything if a marked target bundle is still running.
for p in "$OLD_APP" "$EXPLICIT_APP"; do
  [ -n "$p" ] || continue
  if [ -d "$p" ] && app_marked "$p"; then check_app_not_running "$p"; fi
done

while IFS= read -r d; do [ -z "$d" ] || remove_marked "$d"; done <<EOF
$(mf_rows | cut -f2)
$(acp_roots)
EOF

[ -z "$OLD_BIN" ] || rm -f "$OLD_BIN"
rm -f "$PREFIX/apex" "$PREFIX/apex.exe"
remove_app "$OLD_APP" "$EXPLICIT_APP"
rm -f "$MANIFEST"
rmdir "$(dirname "$MANIFEST")" 2>/dev/null
STORE_DIR=${APEX_STORE_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/apex/store}
if [ -d "$STORE_DIR" ]; then
  if [ "$PURGE_STORE" -eq 1 ]; then
    rm -rf "$STORE_DIR"
    echo "[ok] removed Global Apex Store: $STORE_DIR"
  else
    echo "[note] Global Apex Store kept at $STORE_DIR (re-run with --purge-store to remove it too)."
  fi
fi
echo "[ok] apex removed. Restart your frontend."
exit 0
