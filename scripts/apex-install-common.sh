# Sourced by install.sh and uninstall.sh (POSIX sh). apex-install-common.ps1 is the PowerShell twin:
# keep flags, marks, the manifest and exit codes in step. Callers set APEX_CONF (workflows.conf).
# Supported integrations: t3 (T3 Code) and apexcode (ApexCode) ONLY — both multi-ACP frontends.
# Exit codes: 0 ok, 1 ownership or prerequisite conflict, 2 missing go, 64 usage error.

APEX_MARK=.apex-installed
TAB=$(printf '\t')
case $(uname -s 2>/dev/null) in MINGW* | MSYS* | CYGWIN*) EXE=.exe ;; *) EXE= ;; esac

die() { code=$1; shift; echo "error: $*" >&2; exit "$code"; }
warn() { echo "warning: $*" >&2; }

apex_resolve_env() {
  [ -n "$HOME" ] || die 64 "HOME is not set"
  CONFIG_DIR=${CONFIG_DIR:-${CLAUDE_CONFIG_DIR:-$HOME/.claude}}
  MANIFEST=${XDG_CONFIG_HOME:-$HOME/.config}/apex/manifest
}

# ---- integrations (t3 and apexcode ONLY) ----

integration_name() {
  case $1 in
    t3) echo "T3 Code (multi-ACP)" ;;
    apexcode) echo "ApexCode (multi-ACP)" ;;
    both) echo "T3 Code + ApexCode (both multi-ACP frontends)" ;;
  esac
}

# Validates and normalizes $INTEGRATION (t3, apexcode, both, or comma-list t3,apexcode -> both).
normalize_integration() {
  raw=$1
  [ -n "$raw" ] || die 64 "--integration needs one of: t3, apexcode, both"
  case ",$raw," in *,,*) die 64 "--integration '$raw' has an empty entry" ;; esac
  has_t3=0; has_ac=0
  for tok in $(echo "$raw" | tr ',' ' '); do
    case $tok in
      t3) has_t3=1 ;;
      apexcode) has_ac=1 ;;
      both) has_t3=1; has_ac=1 ;;
      *) die 64 "unknown integration '$tok' (supported: t3, apexcode, both)" ;;
    esac
  done
  if [ "$has_t3" = 1 ] && [ "$has_ac" = 1 ]; then echo both
  elif [ "$has_ac" = 1 ]; then echo apexcode
  else echo t3; fi
}

conf_skills() { sed -n "s/^$1:[[:space:]]*//p" "$APEX_CONF" | tr -d '\r'; }

integration_skills() {
  case $1 in
    both) { conf_skills t3; conf_skills apexcode; } | tr ' ' '\n' | awk 'NF && !seen[$0]++' ;;
    *) conf_skills "$1" | tr ' ' '\n' | awk 'NF' ;;
  esac
}

# Both T3 Code and ApexCode host ACP backends (agents, claude, codex, gemini).
acp_roots() {
  printf '%s/.agents/skills\n' "$HOME"
  printf '%s/skills\n' "$CONFIG_DIR"
  printf '%s/skills\n' "${CODEX_HOME:-$HOME/.codex}"
  printf '%s/skills\n' "${GEMINI_CONFIG_DIR:-$HOME/.gemini/config}"
}

targets() {
  acp_roots | awk -v integ="$INTEGRATION" '!seen[$0]++ { printf "%s\t%s\n", integ, $0 }'
}

# ---- manifest and previous install ----

mf_get() { [ -f "$MANIFEST" ] && awk -F'\t' -v k="$1" '$1 == k { print $2; exit }' "$MANIFEST"; }
mf_rows() { [ -f "$MANIFEST" ] && awk -F'\t' '$1 == "skills" { print $2 "\t" $3 }' "$MANIFEST"; }

prev_integration() {
  val=$(mf_get integration)
  if [ -n "$val" ]; then echo "$val"; return; fi
  # Upgrade smoothly from v1 manifests whose skills rows named t3 or apexcode.
  vals=$(mf_rows | awk -F'\t' '$1 == "t3" || $1 == "apexcode" || $1 == "both" { if (!seen[$1]++) printf "%s%s", (n++ ? "," : ""), $1 }')
  [ -z "$vals" ] || normalize_integration "$vals"
}

# ---- ownership marks ----

remove_marked() {
  [ -d "$1" ] || return 0
  for d in "$1"/*/; do
    if [ -f "${d}$APEX_MARK" ]; then rm -rf "$d" || die 1 "cannot remove $d"; fi
  done
}

app_marked() { [ -f "$1/Contents/Resources/$APEX_MARK" ]; }

# Returns 0 if any process is executing from inside the given .app bundle (including helper apps).
app_running() {
  bundle=${1%/}
  [ -n "$bundle" ] && [ -d "$bundle" ] || return 1
  real=$(cd "$bundle" 2>/dev/null && pwd -P) || real=$bundle
  real=${real%/}
  p1=$bundle/Contents/
  p2=$real/Contents/
  ps_bin=ps
  command -v ps >/dev/null 2>&1 || ps_bin=/bin/ps
  if "$ps_bin" -axo pid=,comm= 2>/dev/null | awk -v self="$$" -v p1="$p1" -v p2="$p2" '
    {
      line = $0
      sub(/^[[:space:]]*/, "", line)
      pid = line
      sub(/[[:space:]].*$/, "", pid)
      if (pid == self) next
      sub(/^[0-9]+[[:space:]]+/, "", line)
      if (substr(line, 1, length(p1)) == p1 || substr(line, 1, length(p2)) == p2) {
        found = 1
        exit 0
      }
    }
    END { exit(found ? 0 : 1) }
  '; then
    return 0
  fi
  if [ -d /proc ]; then
    for exe_link in /proc/[0-9]*/exe; do
      [ -L "$exe_link" ] || continue
      exe_pid=${exe_link#/proc/}
      exe_pid=${exe_pid%/exe}
      [ "$exe_pid" != "$$" ] || continue
      exe_path=$(readlink "$exe_link" 2>/dev/null) || continue
      case $exe_path in
        "$p1"* | "$p2"*) return 0 ;;
      esac
    done
  fi
  return 1
}

check_app_not_running() {
  for p in "$@"; do
    [ -n "$p" ] || continue
    if [ -d "$p" ] && app_running "$p"; then
      die 1 "$p is currently running; quit it before removing or replacing it"
    fi
  done
}

remove_app() {
  for p in "$@"; do
    [ -n "$p" ] || continue
    if [ -d "$p" ] && app_marked "$p"; then
      check_app_not_running "$p"
      rm -rf "$p" || die 1 "cannot remove $p"
    fi
  done
}
