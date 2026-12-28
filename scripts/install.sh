#!/bin/sh
# install.sh -- install apex and its multi-ACP skills for T3 Code and/or ApexCode.
# POSIX sh. Windows counterpart: install.ps1. Undo with uninstall.sh.

here=$(cd "$(dirname "$0")" && pwd) || exit 1
REPO=$(dirname "$here")
APEX_CONF=$here/workflows.conf
. "$here/apex-install-common.sh"

usage() {
  cat <<'EOF'
Usage: scripts/install.sh [options]

  --integration I         t3 (default; T3 Code multi-ACP), apexcode (ApexCode multi-ACP), or both
                          (alias: --harness)
  --prefix DIR            where apex goes (default ~/.local/bin; must be on PATH)
  --config-dir DIR        Claude ACP config root (default $CLAUDE_CONFIG_DIR or ~/.claude)
  --with-app[=no|yes]     install (or remove) ApexCode.app (macOS Apple Silicon arm64 only)
  --app-dir DIR           where ApexCode.app goes (default /Applications)
  --custom, --interactive ask for each choice
  --yes, --non-interactive  never ask
  --check                 run preflight checks and exit, writing nothing
  --bin FILE              install this apex binary instead of building one with go
  -h, --help              this text

Only two multi-ACP frontend integrations are supported: t3 and apexcode (or both).
Without --integration an interactive terminal is asked; otherwise the previous install's
choice is kept, else t3. Exit: 0 ok, 1 conflict, 2 missing go, 64 usage.
EOF
}
usage_err() { echo "error: $*" >&2; echo "run scripts/install.sh --help" >&2; exit 64; }

INTEGRATION= PREFIX= CONFIG_DIR= APP= APP_DIR= APP_DIR_SET=0 BIN=
CHECK=0 MODE=
while [ $# -gt 0 ]; do
  case $1 in
    --integration | --harness | --prefix | --config-dir | --app-dir | --bin)
      [ $# -ge 2 ] || usage_err "$1 needs a value"
      case $1 in
        --integration | --harness) INTEGRATION=$2 ;;
        --prefix) PREFIX=$2 ;;
        --config-dir) CONFIG_DIR=$2 ;;
        --app-dir) APP_DIR=$2; APP_DIR_SET=1 ;;
        --bin) BIN=$2 ;;
      esac
      shift
      ;;
    --with-app | --with-app=yes) APP=yes ;;
    --with-app=no) APP=no ;;
    --with-app=*) usage_err "$1: use =yes or =no" ;;
    --custom | --interactive) [ "$MODE" = yes ] || MODE=ask ;;
    --yes | --non-interactive) MODE=yes ;;
    --check) CHECK=1 ;;
    -h | --help) usage; exit 0 ;;
    *) usage_err "unknown option $1" ;;
  esac
  shift
done

apex_resolve_env
PREFIX=${PREFIX:-$HOME/.local/bin}
DEFAULT_APP_DIR=${APEX_DEFAULT_APP_DIR:-/Applications}
APP_DIR=${APP_DIR:-$DEFAULT_APP_DIR}
APP_DEST=$APP_DIR/ApexCode.app
INSTALLED_APP=$(mf_get app)
EXPLICIT_APP=
[ "$APP_DIR_SET" = 0 ] || EXPLICIT_APP=$APP_DEST
HOST_OS=${APEX_UNAME_S:-$(uname -s 2>/dev/null)}
HOST_ARCH=${APEX_UNAME_M:-$(uname -m 2>/dev/null)}
[ -n "$(conf_skills t3)" ] && [ -n "$(conf_skills apexcode)" ] || die 1 "$APEX_CONF must list both t3 and apexcode skill sets"
if [ -n "$INTEGRATION" ]; then INTEGRATION=$(normalize_integration "$INTEGRATION") || exit $?; fi

ask() { printf '%s' "$1"; IFS= read -r REPLY || REPLY=; }

pick_integration() {
  def=1; case $PREV_INTEG in apexcode) def=2 ;; both) def=3 ;; esac
  echo "Multi-ACP Frontend Integration:"
  echo "  1) $(integration_name t3)"
  echo "  2) $(integration_name apexcode)"
  echo "  3) $(integration_name both)"
  ask "Choose [$def]: "
  case ${REPLY:-$def} in
    1) INTEGRATION=t3 ;;
    2) INTEGRATION=apexcode ;;
    3) INTEGRATION=both ;;
    *) INTEGRATION=$(normalize_integration "$REPLY") || exit $? ;;
  esac
}

PREV_INTEG=$(prev_integration)
PROMPT=0
if [ "$MODE" = ask ]; then PROMPT=1
elif [ "$MODE" != yes ] && [ -z "$INTEGRATION" ] && [ -t 0 ]; then PROMPT=1; fi

KEPT=0
if [ -z "$INTEGRATION" ]; then
  if [ "$PROMPT" = 1 ]; then pick_integration
  elif [ -n "$PREV_INTEG" ]; then INTEGRATION=$PREV_INTEG; KEPT=1
  else INTEGRATION=t3; fi
fi
[ "$KEPT" = 0 ] || echo "keeping integration $INTEGRATION from previous install; pass --integration t3|apexcode|both to change"

TARGETS=$(targets)
SKILLS=$(integration_skills "$INTEGRATION")
BIN_DEST=$PREFIX/apex$EXE

if [ "$PROMPT" = 1 ]; then
  echo "Will install:"
  echo "  integration: $(integration_name "$INTEGRATION") ($INTEGRATION)"
  echo "  skills:      $(echo $SKILLS)"
  while IFS=$TAB read -r h d; do echo "  acp root:    $d"; done <<EOF
$TARGETS
EOF
  echo "  apex:        $BIN_DEST"
  if [ "$APP" = yes ]; then
    echo "  apexcode app: yes ($APP_DEST)"
  elif [ "$APP" = no ]; then
    echo "  apexcode app: no (${INSTALLED_APP:-${EXPLICIT_APP:-none}})"
  fi
  ask "Proceed? [Y/n] "
  case $REPLY in n | N | no | NO | No) echo "aborted; nothing written"; exit 1 ;; esac
fi

# ---- preflight: every check, zero writes ----

if [ -z "$BIN" ] && ! command -v go >/dev/null 2>&1; then die 2 "go is not on PATH, so apex cannot be built; install Go or pass --bin FILE"; fi
[ -z "$BIN" ] || [ -f "$BIN" ] || usage_err "--bin $BIN is not a file"
for l in "$CONFIG_DIR/bin/apex" "$CONFIG_DIR/bin/apex.exe"; do
  [ -e "$l" ] && die 1 "$l is a legacy Apex v0.3 install and shadows the new apex on PATH; remove it first"
done
for s in $SKILLS; do
  [ -f "$REPO/skills/$s/SKILL.md" ] || die 1 "skills/$s/SKILL.md is missing from $REPO"
done
while IFS=$TAB read -r h d; do
  for s in $SKILLS; do
    if [ -e "$d/$s" ] && [ ! -f "$d/$s/$APEX_MARK" ]; then die 1 "$d/$s exists and was not installed by apex; move it first"; fi
  done
done <<EOF
$TARGETS
EOF
if [ "$APP" = yes ]; then
  if [ "$HOST_OS" != Darwin ]; then
    die 1 "--with-app is supported on macOS Apple Silicon (M-series, arm64) only; use make app-package-linux or app-package-windows on $HOST_OS"
  fi
  if [ "$HOST_ARCH" != arm64 ]; then
    die 1 "ApexCode on macOS requires Apple Silicon (M-series, arm64); Intel ($HOST_ARCH) is not supported"
  fi
  command -v go >/dev/null 2>&1 || die 2 "go is not on PATH; --with-app needs Go to build ApexCode"
  command -v npm >/dev/null 2>&1 || die 2 "npm is not on PATH; --with-app needs Node.js/npm to build ApexCode"
  command -v codesign >/dev/null 2>&1 || die 2 "codesign is not on PATH; install Xcode Command Line Tools"
  [ -f "$REPO/app/go.mod" ] || die 1 "app/go.mod is missing from $REPO"
  if [ -e "$APP_DEST" ] && ! app_marked "$APP_DEST"; then
    die 1 "$APP_DEST exists and was not installed by apex; move it first"
  fi
  check_app_not_running "$APP_DEST"
  if [ -n "$INSTALLED_APP" ] && [ "$INSTALLED_APP" != "$APP_DEST" ] && [ -d "$INSTALLED_APP" ] && app_marked "$INSTALLED_APP"; then
    check_app_not_running "$INSTALLED_APP"
  fi
elif [ "$APP" = no ]; then
  for p in "$INSTALLED_APP" "$EXPLICIT_APP"; do
    [ -n "$p" ] || continue
    if [ -d "$p" ] && app_marked "$p"; then check_app_not_running "$p"; fi
  done
fi
if [ "$CHECK" = 1 ]; then echo "[ok] preflight passed; nothing written"; exit 0; fi

# ---- install ----

mkdir -p "$PREFIX" || die 1 "cannot create $PREFIX"
if [ -n "$BIN" ]; then SRC=$BIN
else
  (cd "$REPO" && GOWORK=off go build -trimpath -o "bin/apex$EXE" ./cmd/apex) || die 1 "go build failed"
  SRC=$REPO/bin/apex$EXE
fi
cp "$SRC" "$BIN_DEST.tmp" && mv -f "$BIN_DEST.tmp" "$BIN_DEST" || die 1 "cannot copy apex to $BIN_DEST"
chmod +x "$BIN_DEST" 2>/dev/null
OLD_BIN=$(mf_get bin)
if [ -n "$OLD_BIN" ] && [ "$OLD_BIN" != "$BIN_DEST" ] && [ -f "$OLD_BIN" ]; then rm -f "$OLD_BIN"; fi

while IFS=$TAB read -r h d; do remove_marked "$d"; done <<EOF
$(mf_rows)
$TARGETS
EOF
while IFS=$TAB read -r h d; do
  mkdir -p "$d" || die 1 "cannot create $d"
  for s in $SKILLS; do
    cp -R "$REPO/skills/$s" "$d/$s" || die 1 "cannot copy skill $s to $d"
    : >"$d/$s/$APEX_MARK" || die 1 "cannot mark $d/$s"
  done
done <<EOF
$TARGETS
EOF

if [ "$APP" = yes ]; then
  mkdir -p "$APP_DIR" || die 1 "cannot create $APP_DIR"
  (cd "$REPO/app/frontend" && if [ -f package-lock.json ]; then npm ci; else npm install; fi && npm run build) || die 1 "ApexCode frontend build failed"
  (cd "$REPO/app" && mkdir -p bin && \
    CGO_ENABLED=1 GOOS=darwin GOARCH=arm64 MACOSX_DEPLOYMENT_TARGET=13.0 CGO_CFLAGS=-mmacosx-version-min=13.0 CGO_LDFLAGS=-mmacosx-version-min=13.0 \
    go build -tags production -trimpath -ldflags="-w -s" -o bin/apexcode .) || die 1 "ApexCode Go build failed"
  APP_STAGE=$(mktemp -d "${TMPDIR:-/tmp}/apexcode-app.XXXXXX") || die 1 "cannot create staging dir"
  mkdir -p "$APP_STAGE/ApexCode.app/Contents/MacOS" "$APP_STAGE/ApexCode.app/Contents/Resources" || { rm -rf "$APP_STAGE"; die 1 "cannot stage ApexCode.app"; }
  cp "$REPO/app/bin/apexcode" "$APP_STAGE/ApexCode.app/Contents/MacOS/apexcode" && \
    cp "$REPO/app/build/darwin/Info.plist" "$APP_STAGE/ApexCode.app/Contents/Info.plist" && \
    cp "$REPO/app/build/darwin/icons.icns" "$APP_STAGE/ApexCode.app/Contents/Resources/icons.icns" || { rm -rf "$APP_STAGE"; die 1 "cannot copy ApexCode bundle assets"; }
  if [ -f "$REPO/app/build/darwin/Assets.car" ]; then
    cp "$REPO/app/build/darwin/Assets.car" "$APP_STAGE/ApexCode.app/Contents/Resources/Assets.car" || { rm -rf "$APP_STAGE"; die 1 "cannot copy Assets.car"; }
  fi
  : >"$APP_STAGE/ApexCode.app/Contents/Resources/$APEX_MARK" || { rm -rf "$APP_STAGE"; die 1 "cannot mark ApexCode.app"; }
  xattr -cr "$APP_STAGE/ApexCode.app" && \
    codesign --force --deep --sign - "$APP_STAGE/ApexCode.app" && \
    codesign --verify --deep --strict "$APP_STAGE/ApexCode.app" || { rm -rf "$APP_STAGE"; die 1 "codesign failed for ApexCode.app"; }
  if [ -n "$INSTALLED_APP" ] && [ "$INSTALLED_APP" != "$APP_DEST" ]; then remove_app "$INSTALLED_APP"; fi
  check_app_not_running "$APP_DEST"
  rm -rf "$APP_DEST" && mv "$APP_STAGE/ApexCode.app" "$APP_DEST" || { rm -rf "$APP_STAGE"; die 1 "cannot install ApexCode.app to $APP_DEST"; }
  rm -rf "$APP_STAGE"
  INSTALLED_APP=$APP_DEST
elif [ "$APP" = no ]; then
  remove_app "$INSTALLED_APP" "$EXPLICIT_APP"
  INSTALLED_APP=
fi

mkdir -p "$(dirname "$MANIFEST")" || die 1 "cannot create $(dirname "$MANIFEST")"
tmp=$MANIFEST.tmp.$$
{
  printf 'version\t2\nintegration\t%s\nbin\t%s\nconfig\t%s\n' "$INTEGRATION" "$BIN_DEST" "$CONFIG_DIR"
  [ -z "$INSTALLED_APP" ] || printf 'app\t%s\n' "$INSTALLED_APP"
  while IFS=$TAB read -r h d; do printf 'skills\t%s\t%s\n' "$h" "$d"; done <<EOF
$TARGETS
EOF
} >"$tmp" && mv -f "$tmp" "$MANIFEST" || die 1 "cannot write $MANIFEST"

case ":$PATH:" in *":$PREFIX:"*) ;; *) warn "$PREFIX is not on PATH; every skill calls a bare apex" ;; esac
echo "[ok] apex -> $PREFIX; integration $INTEGRATION ($(echo $SKILLS | wc -w | tr -d ' ') skills) -> $(echo "$TARGETS" | cut -f2 | tr '\n' ' '). Restart your frontend."
