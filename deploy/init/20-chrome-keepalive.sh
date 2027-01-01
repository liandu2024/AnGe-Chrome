#!/usr/bin/env bash
# Ensure Chrome/Chromium automatically respawns inside the Wayland/X11 desktop session if the user
# closes the last tab/window or Chrome exits unexpectedly, preventing a black desktop & lost CDP 9222.
# Also aligns container UI language (LANGUAGE), GTK 3/4 context-menu UI font size, Chrome
# translate_blocked_languages, common extension template seeding/snapshotting, and an optional stdlib
# Python3 asyncio TCP forwarder for cross-container CDP access (0.0.0.0:${CDP_PROXY_PORT} -> 127.0.0.1:9222).
set -eu

CHROME_WRAPPER="wrapped-chrome"
if ! command -v wrapped-chrome >/dev/null 2>&1 && command -v wrapped-chromium >/dev/null 2>&1; then
  CHROME_WRAPPER="wrapped-chromium"
fi

KIOSK_ARG=""
case "${BROWSER_KIOSK:-false}" in
  strict|STRICT|Strict|kiosk|KIOSK|Kiosk)
    KIOSK_ARG="--kiosk about:blank"
    ;;
  fullscreen|FULLSCREEN|Fullscreen)
    KIOSK_ARG="--start-fullscreen about:blank"
    ;;
  *)
    KIOSK_ARG=""
    ;;
esac

CHROME_UI_LANG="${BROWSER_LANG:-zh_CN:zh}"

RAW_UI_FONT_SIZE="${BROWSER_UI_FONT_SIZE:-9}"
case "$RAW_UI_FONT_SIZE" in
  7|8|9|10|11|12|13|14|15|16)
    BROWSER_UI_FONT_SIZE="$RAW_UI_FONT_SIZE"
    ;;
  *)
    BROWSER_UI_FONT_SIZE="9"
    ;;
esac

upsert_gtk_font_setting() {
  local ini_file="$1"
  local font_val="Sans ${BROWSER_UI_FONT_SIZE}"
  local dir
  dir="$(dirname "$ini_file")"
  mkdir -p "$dir"
  chown abc:abc "/config/.config" "$dir" 2>/dev/null || true

  if [ ! -f "$ini_file" ]; then
    printf '[Settings]\ngtk-font-name=%s\n' "$font_val" > "$ini_file"
  elif grep -Eq '^[[:space:]]*gtk-font-name[[:space:]]*=' "$ini_file"; then
    local tmp="${ini_file}.tmp.$$"
    awk -v fv="$font_val" '
      /^[[:space:]]*gtk-font-name[[:space:]]*=/ {
        print "gtk-font-name=" fv
        next
      }
      { print }
    ' "$ini_file" > "$tmp"
    mv "$tmp" "$ini_file"
  elif grep -Fq '[Settings]' "$ini_file"; then
    local tmp="${ini_file}.tmp.$$"
    awk -v fv="$font_val" '
      { print }
      $0 == "[Settings]" && !done {
        print "gtk-font-name=" fv
        done = 1
      }
    ' "$ini_file" > "$tmp"
    mv "$tmp" "$ini_file"
  else
    printf '\n[Settings]\ngtk-font-name=%s\n' "$font_val" >> "$ini_file"
  fi
  chmod 644 "$ini_file" 2>/dev/null || true
  chown abc:abc "$ini_file" 2>/dev/null || true
}

upsert_gtk_font_setting "/config/.config/gtk-3.0/settings.ini"
upsert_gtk_font_setting "/config/.config/gtk-4.0/settings.ini"

# BEGIN_ANGE_PULSE_DAEMON_CONF_SH
# Align PulseAudio daemon sample rate to 48000Hz before Selkies/PulseAudio starts so Chromium outputs
# 48kHz natively (resample method: copy), eliminating 44.1kHz -> 48kHz resampling CPU overhead.
upsert_pulse_daemon_conf() {
  local conf_file="$1"
  local dir
  dir="$(dirname "$conf_file")"
  mkdir -p "$dir"
  chown abc:abc "/config/.config" "$dir" 2>/dev/null || true

  if [ ! -f "$conf_file" ]; then
    printf 'default-sample-rate = 48000\nalternate-sample-rate = 48000\n' > "$conf_file"
  else
    local tmp="${conf_file}.tmp.$$"
    awk '
      /^[[:space:]]*default-sample-rate[[:space:]]*=/ {
        if (!seen_def) {
          print "default-sample-rate = 48000"
          seen_def = 1
        }
        next
      }
      /^[[:space:]]*alternate-sample-rate[[:space:]]*=/ {
        if (!seen_alt) {
          print "alternate-sample-rate = 48000"
          seen_alt = 1
        }
        next
      }
      { print }
      END {
        if (!seen_def) print "default-sample-rate = 48000"
        if (!seen_alt) print "alternate-sample-rate = 48000"
      }
    ' "$conf_file" > "$tmp"
    mv "$tmp" "$conf_file"
  fi
  chmod 644 "$conf_file" 2>/dev/null || true
  chown abc:abc "$conf_file" 2>/dev/null || true
}
# END_ANGE_PULSE_DAEMON_CONF_SH

upsert_pulse_daemon_conf "/config/.config/pulse/daemon.conf"

# BEGIN_ANGE_FONTCONFIG_SH
# Configure generic font fallback chains (/etc/fonts/conf.d/99-ange-fonts.conf, priority 99 > 70-fonts-noto-cjk.conf),
# normalize zh medium (500) weight to regular (400), and refresh /usr/local/share/fonts/ange cache. Strictly configures
# generic families ONLY (sans-serif, system-ui, serif, monospace, ui-monospace) — never hijacking named site fonts (e.g. PingFang SC /
# Microsoft YaHei) via family mode="assign" so website @font-face & explicit font-family declarations always take precedence.
configure_ange_fontconfig() {
  local fonts_dir="${ANGE_FONTS_MOUNT_DIR:-/usr/local/share/fonts/ange}"
  local out_conf="${ANGE_FONTCONFIG_OUT:-/etc/fonts/conf.d/99-ange-fonts.conf}"
  local raw_fallback="${ANGE_FONT_FALLBACK:-}"
  local raw_latin_fallback="${ANGE_FONT_LATIN_FALLBACK:-}"
  local raw_mono_fallback="${ANGE_FONT_MONO_FALLBACK:-}"

  if [ ! -d "$fonts_dir" ] && [ -z "$raw_fallback" ] && [ -z "$raw_latin_fallback" ] && [ -z "$raw_mono_fallback" ]; then
    return 0
  fi

  if [ -z "${ANGE_FONTCONFIG_OUT:-}" ] && [ -f "/etc/fonts/local.conf" ] && grep -Fq "/usr/local/share/fonts/ange" "/etc/fonts/local.conf" 2>/dev/null; then
    rm -f "/etc/fonts/local.conf" 2>/dev/null || true
  fi

  local conf_dir
  conf_dir="$(dirname "$out_conf")"
  mkdir -p "$conf_dir" 2>/dev/null || true

  if command -v python3 >/dev/null 2>&1; then
    ANGE_FC_DIR="$fonts_dir" ANGE_FC_OUT="$out_conf" ANGE_FC_FALLBACK="$raw_fallback" ANGE_FC_LATIN_FALLBACK="$raw_latin_fallback" ANGE_FC_MONO_FALLBACK="$raw_mono_fallback" python3 - <<'PYFONTCONF' || true
from __future__ import annotations
import os
import xml.sax.saxutils as saxutils

fonts_dir = os.environ.get("ANGE_FC_DIR", "/usr/local/share/fonts/ange").strip() or "/usr/local/share/fonts/ange"
out_path = (
    os.environ.get("ANGE_FC_OUT", "/etc/fonts/conf.d/99-ange-fonts.conf").strip()
    or "/etc/fonts/conf.d/99-ange-fonts.conf"
)
raw_fb = os.environ.get("ANGE_FC_FALLBACK", "")
clean_chars = [ch for ch in raw_fb if ord(ch) >= 32 and ord(ch) != 127]
fb = " ".join("".join(clean_chars).split())[:80] or "HarmonyOS Sans SC"

raw_latin = os.environ.get("ANGE_FC_LATIN_FALLBACK", "")
clean_latin_chars = [ch for ch in raw_latin if ord(ch) >= 32 and ord(ch) != 127]
latin_fb = " ".join("".join(clean_latin_chars).split())[:80]

raw_mono = os.environ.get("ANGE_FC_MONO_FALLBACK", "")
clean_mono_chars = [ch for ch in raw_mono if ord(ch) >= 32 and ord(ch) != 127]
mono_fb = " ".join("".join(clean_mono_chars).split())[:80]

latin_prefix: list[str] = []
if latin_fb:
    latin_prefix.append(latin_fb)
    if latin_fb.lower() == "inter":
        latin_prefix.append("Inter Variable")
    elif latin_fb.lower() == "inter variable":
        latin_prefix.append("Inter")

sans_candidates = [
    *latin_prefix,
    fb,
    "HarmonyOS Sans SC",
    "MiSans",
    "Noto Sans CJK SC",
    "Inter",
    "Inter Variable",
    "Liberation Sans",
    "Noto Color Emoji",
]
sans_chain: list[str] = []
seen: set[str] = set()
for item in sans_candidates:
    key = item.lower()
    if key not in seen:
        seen.add(key)
        sans_chain.append(item)

serif_chain = [
    "Songti SC",
    "SimSun",
    "Noto Serif SC",
    "Noto Serif CJK SC",
    "Noto Serif",
    "Liberation Serif",
    "Noto Color Emoji",
]

mono_prefix: list[str] = []
if mono_fb:
    mono_prefix.append(mono_fb)
    if mono_fb.lower() == "jetbrains mono":
        mono_prefix.append("JetBrainsMono")
    elif mono_fb.lower() == "jetbrainsmono":
        mono_prefix.append("JetBrains Mono")
    elif mono_fb.lower() == "sf mono":
        mono_prefix.append(".SF NS Mono")

mono_candidates = [
    *mono_prefix,
    "SF Mono",
    "JetBrains Mono",
    "Noto Sans Mono CJK SC",
    "Liberation Mono",
    "Noto Color Emoji",
]
mono_chain: list[str] = []
seen_mono: set[str] = set()
for item in mono_candidates:
    key = item.lower()
    if key not in seen_mono:
        seen_mono.add(key)
        mono_chain.append(item)

def render_alias(generic_name: str, chain: list[str]) -> str:
    lines = [
        "  <alias>",
        f"    <family>{saxutils.escape(generic_name)}</family>",
        "    <prefer>",
    ]
    for fam in chain:
        lines.append(f"      <family>{saxutils.escape(fam)}</family>")
    lines.extend([
        "    </prefer>",
        "  </alias>",
    ])
    return "\n".join(lines)

def render_generic_match(generic_name: str, chain: list[str]) -> str:
    lines = [
        '  <match target="pattern">',
        f'    <test name="family" qual="any"><string>{saxutils.escape(generic_name)}</string></test>',
        '    <edit name="family" mode="prepend" binding="strong">',
    ]
    for fam in chain:
        lines.append(f"      <string>{saxutils.escape(fam)}</string>")
    lines.extend([
        "    </edit>",
        "  </match>",
    ])
    return "\n".join(lines)

def render_zh_noto_preempt_match(generic_name: str, noto_injected: str, chain: list[str]) -> str:
    esc_noto = saxutils.escape(noto_injected)
    esc_gen = saxutils.escape(generic_name)
    lines = [
        '  <match target="pattern">',
        '    <test name="lang" compare="contains"><string>zh</string></test>',
        f'    <test name="family" qual="any"><string>{esc_noto}</string></test>',
        f'    <test name="family" qual="first" compare="not_eq"><string>{esc_noto}</string></test>',
        f'    <test name="family" qual="any"><string>{esc_gen}</string></test>',
        '    <edit name="family" mode="prepend" binding="strong">',
    ]
    for fam in chain:
        lines.append(f"      <string>{saxutils.escape(fam)}</string>")
    lines.extend([
        "    </edit>",
        "  </match>",
    ])
    return "\n".join(lines)

def render_zh_medium_weight_normalize_match() -> str:
    return "\n".join([
        '  <match target="pattern">',
        '    <test name="lang" compare="contains">',
        '      <string>zh</string>',
        '    </test>',
        '    <test name="weight" compare="more">',
        '      <const>regular</const>',
        '    </test>',
        '    <test name="weight" compare="less">',
        '      <const>demibold</const>',
        '    </test>',
        '    <edit name="weight" mode="assign">',
        '      <const>regular</const>',
        '    </edit>',
        '  </match>',
    ])

xml_doc = "\n".join([
    '<?xml version="1.0"?>',
    '<!DOCTYPE fontconfig SYSTEM "urn:fontconfig:fonts.dtd">',
    "<fontconfig>",
    f"  <dir>{saxutils.escape(fonts_dir)}</dir>",
    render_alias("sans-serif", sans_chain),
    render_alias("system-ui", sans_chain),
    render_alias("serif", serif_chain),
    render_alias("monospace", mono_chain),
    render_alias("ui-monospace", mono_chain),
    render_generic_match("sans-serif", sans_chain),
    render_generic_match("system-ui", sans_chain),
    render_generic_match("serif", serif_chain),
    render_generic_match("monospace", mono_chain),
    render_generic_match("ui-monospace", mono_chain),
    render_zh_noto_preempt_match("sans-serif", "Noto Sans CJK SC", sans_chain),
    render_zh_noto_preempt_match("serif", "Noto Serif CJK SC", serif_chain),
    render_zh_noto_preempt_match("monospace", "Noto Sans Mono CJK SC", mono_chain),
    render_zh_medium_weight_normalize_match(),
    "</fontconfig>",
    "",
])

tmp_path = f"{out_path}.tmp.{os.getpid()}"
with open(tmp_path, "w", encoding="utf-8") as f:
    f.write(xml_doc)
os.chmod(tmp_path, 0o644)
os.replace(tmp_path, out_path)
PYFONTCONF
  else
    local xml_escape_sed='s/&/\&amp;/g; s/</\&lt;/g; s/>/\&gt;/g; s/"/\&quot;/g; s/'"'"'/\&apos;/g'
    # cut -c may count bytes in a C locale. Count UTF-8 leading bytes so the
    # 80-character settings limit never splits a multibyte family name.
    clean_font_family() {
      printf '%s' "$1" | LC_ALL=C tr -d '\000-\037\177' | LC_ALL=C awk '{
        $1=$1
        for (i=1; i<=length($0); i++) {
          ch=substr($0, i, 1)
          if (ch !~ /[\200-\277]/ && ++chars>80) break
          printf "%s", ch
        }
      }'
    }
    local clean_fb
    clean_fb="$(clean_font_family "$raw_fallback")"
    if [ -z "$clean_fb" ]; then
      clean_fb="HarmonyOS Sans SC"
    fi
    local clean_latin_fb
    clean_latin_fb="$(clean_font_family "$raw_latin_fallback")"
    local clean_mono_fb
    clean_mono_fb="$(clean_font_family "$raw_mono_fallback")"
    local esc_dir
    esc_dir="$(printf '%s' "$fonts_dir" | sed "$xml_escape_sed")"
    local tmp_conf="${out_conf}.tmp.$$"
    emit_sans_tags() {
      local tag="$1"
      {
        if [ -n "$clean_latin_fb" ]; then
          printf '%s\n' "$clean_latin_fb"
          case "$(printf '%s' "$clean_latin_fb" | tr '[:upper:]' '[:lower:]')" in
            inter)
              printf 'Inter Variable\n'
              ;;
            "inter variable")
              printf 'Inter\n'
              ;;
          esac
        fi
        printf '%s\nHarmonyOS Sans SC\nMiSans\nNoto Sans CJK SC\nInter\nInter Variable\nLiberation Sans\nNoto Color Emoji\n' "$clean_fb"
      } | awk '!seen[tolower($0)]++' | while IFS= read -r fam; do
        [ -n "$fam" ] || continue
        esc_fam="$(printf '%s' "$fam" | sed "$xml_escape_sed")"
        printf '      <%s>%s</%s>\n' "$tag" "$esc_fam" "$tag"
      done
    }
    emit_mono_tags() {
      local tag="$1"
      {
        if [ -n "$clean_mono_fb" ]; then
          printf '%s\n' "$clean_mono_fb"
          case "$(printf '%s' "$clean_mono_fb" | tr '[:upper:]' '[:lower:]')" in
            "jetbrains mono")
              printf 'JetBrainsMono\n'
              ;;
            jetbrainsmono)
              printf 'JetBrains Mono\n'
              ;;
            "sf mono")
              printf '.SF NS Mono\n'
              ;;
          esac
        fi
        printf 'SF Mono\nJetBrains Mono\nNoto Sans Mono CJK SC\nLiberation Mono\nNoto Color Emoji\n'
      } | awk '!seen[tolower($0)]++' | while IFS= read -r fam; do
        [ -n "$fam" ] || continue
        esc_fam="$(printf '%s' "$fam" | sed "$xml_escape_sed")"
        printf '      <%s>%s</%s>\n' "$tag" "$esc_fam" "$tag"
      done
    }
    {
      printf '<?xml version="1.0"?>\n<!DOCTYPE fontconfig SYSTEM "urn:fontconfig:fonts.dtd">\n<fontconfig>\n'
      printf '  <dir>%s</dir>\n' "$esc_dir"
      for gen in sans-serif system-ui; do
        printf '  <alias>\n    <family>%s</family>\n    <prefer>\n' "$gen"
        emit_sans_tags "family"
        printf '    </prefer>\n  </alias>\n'
      done
      printf '  <alias>\n    <family>serif</family>\n    <prefer>\n'
      for fam in "Songti SC" "SimSun" "Noto Serif SC" "Noto Serif CJK SC" "Noto Serif" "Liberation Serif" "Noto Color Emoji"; do
        printf '      <family>%s</family>\n' "$fam"
      done
      printf '    </prefer>\n  </alias>\n'
      for gen in monospace ui-monospace; do
        printf '  <alias>\n    <family>%s</family>\n    <prefer>\n' "$gen"
        emit_mono_tags "family"
        printf '    </prefer>\n  </alias>\n'
      done
      for gen in sans-serif system-ui; do
        printf '  <match target="pattern">\n    <test name="family" qual="any"><string>%s</string></test>\n    <edit name="family" mode="prepend" binding="strong">\n' "$gen"
        emit_sans_tags "string"
        printf '    </edit>\n  </match>\n'
      done
      printf '  <match target="pattern">\n    <test name="family" qual="any"><string>serif</string></test>\n    <edit name="family" mode="prepend" binding="strong">\n'
      for fam in "Songti SC" "SimSun" "Noto Serif SC" "Noto Serif CJK SC" "Noto Serif" "Liberation Serif" "Noto Color Emoji"; do
        printf '      <string>%s</string>\n' "$fam"
      done
      printf '    </edit>\n  </match>\n'
      for gen in monospace ui-monospace; do
        printf '  <match target="pattern">\n    <test name="family" qual="any"><string>%s</string></test>\n    <edit name="family" mode="prepend" binding="strong">\n' "$gen"
        emit_mono_tags "string"
        printf '    </edit>\n  </match>\n'
      done
      printf '  <match target="pattern">\n    <test name="lang" compare="contains"><string>zh</string></test>\n    <test name="family" qual="any"><string>Noto Sans CJK SC</string></test>\n    <test name="family" qual="first" compare="not_eq"><string>Noto Sans CJK SC</string></test>\n    <test name="family" qual="any"><string>sans-serif</string></test>\n    <edit name="family" mode="prepend" binding="strong">\n'
      emit_sans_tags "string"
      printf '    </edit>\n  </match>\n'
      printf '  <match target="pattern">\n    <test name="lang" compare="contains"><string>zh</string></test>\n    <test name="family" qual="any"><string>Noto Serif CJK SC</string></test>\n    <test name="family" qual="first" compare="not_eq"><string>Noto Serif CJK SC</string></test>\n    <test name="family" qual="any"><string>serif</string></test>\n    <edit name="family" mode="prepend" binding="strong">\n'
      for fam in "Songti SC" "SimSun" "Noto Serif SC" "Noto Serif CJK SC" "Noto Serif" "Liberation Serif" "Noto Color Emoji"; do
        printf '      <string>%s</string>\n' "$fam"
      done
      printf '    </edit>\n  </match>\n'
      printf '  <match target="pattern">\n    <test name="lang" compare="contains"><string>zh</string></test>\n    <test name="family" qual="any"><string>Noto Sans Mono CJK SC</string></test>\n    <test name="family" qual="first" compare="not_eq"><string>Noto Sans Mono CJK SC</string></test>\n    <test name="family" qual="any"><string>monospace</string></test>\n    <edit name="family" mode="prepend" binding="strong">\n'
      emit_mono_tags "string"
      printf '    </edit>\n  </match>\n'
      printf '  <match target="pattern">\n    <test name="lang" compare="contains">\n      <string>zh</string>\n    </test>\n    <test name="weight" compare="more">\n      <const>regular</const>\n    </test>\n    <test name="weight" compare="less">\n      <const>demibold</const>\n    </test>\n    <edit name="weight" mode="assign">\n      <const>regular</const>\n    </edit>\n  </match>\n</fontconfig>\n'
    } > "$tmp_conf"
    chmod 0644 "$tmp_conf" 2>/dev/null || true
    mv "$tmp_conf" "$out_conf" 2>/dev/null || true
  fi

  if [ "${ANGE_SKIP_FC_CACHE:-0}" != "1" ] && [ -d "$fonts_dir" ] && command -v fc-cache >/dev/null 2>&1; then
    fc-cache -f "$fonts_dir" >/dev/null 2>&1 || true
  fi
}

configure_ange_fontconfig
# END_ANGE_FONTCONFIG_SH

# Common Chrome extension template role initialization (runs as root before Chrome starts, zero LevelDB lock contention):
# - source (standalone/admin): ensure /ange-ext-templates is writable by user abc (UID 1000).
# - target (user workspace): seed enabled extensions from /ange-ext-templates/<id> strictly according to
#   the workspace's own ExtensionInstallForcelist, never overwriting already-seeded or existing user extension data.
EXT_TEMPLATE_ROLE="${ANGE_EXT_TEMPLATE_ROLE:-}"
if [ "$EXT_TEMPLATE_ROLE" = "source" ] && [ -d "/ange-ext-templates" ]; then
  chmod 0755 /ange-ext-templates 2>/dev/null || true
  chown -R abc:abc /ange-ext-templates 2>/dev/null || true
elif [ "$EXT_TEMPLATE_ROLE" = "target" ] && [ -d "/ange-ext-templates" ] && command -v python3 >/dev/null 2>&1; then
  python3 - <<'PYEXTSEED' || true
# BEGIN_ANGE_EXT_SEED_PY
from __future__ import annotations
import json
import os
import pwd
import re
import shutil
import sys
import time

EXT_ID_RE = re.compile(r"^[a-p]{32}$")


def resolve_owner_ids() -> tuple[int, int] | None:
    override_uid = os.environ.get("ANGE_EXT_SEED_UID", "").strip()
    override_gid = os.environ.get("ANGE_EXT_SEED_GID", "").strip()
    if override_uid and override_gid:
        try:
            return int(override_uid), int(override_gid)
        except ValueError:
            return None
    try:
        pw = pwd.getpwnam("abc")
        return pw.pw_uid, pw.pw_gid
    except KeyError:
        return None


def chown_best_effort(path: str, owner: tuple[int, int] | None) -> None:
    if owner is None:
        return
    try:
        os.chown(path, owner[0], owner[1])
    except OSError:
        pass


def ensure_dir(path: str, owner: tuple[int, int] | None) -> None:
    if not path:
        return
    parent = os.path.dirname(path)
    if parent and parent != path and not os.path.exists(parent):
        ensure_dir(parent, owner)
    if not os.path.exists(path):
        os.makedirs(path, mode=0o755, exist_ok=True)
        try:
            os.chmod(path, 0o755)
        except OSError:
            pass
        chown_best_effort(path, owner)


def load_enabled_forcelist_ids(policy_file: str) -> list[str]:
    if not policy_file or not os.path.isfile(policy_file):
        return []
    try:
        with open(policy_file, "r", encoding="utf-8") as f:
            data = json.load(f)
    except Exception:
        return []
    if not isinstance(data, dict):
        return []
    raw_list = data.get("ExtensionInstallForcelist")
    if not isinstance(raw_list, list):
        return []
    ids: list[str] = []
    seen: set[str] = set()
    for entry in raw_list:
        if not isinstance(entry, str):
            continue
        ext_id = entry.split(";", 1)[0].strip().lower()
        if EXT_ID_RE.fullmatch(ext_id) and ext_id not in seen:
            seen.add(ext_id)
            ids.append(ext_id)
    return ids


def copy_storage_tree_skip_locks(src_dir: str, dst_dir: str, owner: tuple[int, int] | None) -> int:
    copied_files = 0
    for root, dirs, files in os.walk(src_dir, followlinks=False):
        rel = os.path.relpath(root, src_dir)
        target_root = dst_dir if rel == "." else os.path.join(dst_dir, rel)
        ensure_dir(target_root, owner)
        dirs[:] = [d for d in dirs if not os.path.islink(os.path.join(root, d))]
        for fname in files:
            if fname == "LOCK":
                continue
            src_file = os.path.join(root, fname)
            if os.path.islink(src_file) or not os.path.isfile(src_file):
                continue
            dst_file = os.path.join(target_root, fname)
            shutil.copy2(src_file, dst_file)
            try:
                os.chmod(dst_file, 0o644)
            except OSError:
                pass
            chown_best_effort(dst_file, owner)
            copied_files += 1
    return copied_files


def seed_extensions_from_templates() -> int:
    policy_file = (
        os.environ.get("ANGE_EXT_POLICY_FILE", "").strip()
        or "/etc/opt/chrome/policies/managed/ange-chrome.json"
    )
    templates_dir = (
        os.environ.get("ANGE_EXT_TEMPLATES_DIR", "").strip()
        or "/ange-ext-templates"
    )
    profile_default = (
        os.environ.get("ANGE_EXT_PROFILE_DEFAULT", "").strip()
        or "/config/chrome-profile/Default"
    )

    if not os.path.isdir(templates_dir):
        return 0

    enabled_ids = load_enabled_forcelist_ids(policy_file)
    if not enabled_ids:
        return 0

    owner = resolve_owner_ids()
    for ext_id in enabled_ids:
        tpl_ext_dir = os.path.join(templates_dir, ext_id)
        meta_path = os.path.join(tpl_ext_dir, "meta.json")
        if not os.path.isfile(meta_path):
            continue

        marker_path = os.path.join(profile_default, f".ange-ext-seeded-{ext_id}")
        local_dst = os.path.join(profile_default, "Local Extension Settings", ext_id)
        sync_dst = os.path.join(profile_default, "Sync Extension Settings", ext_id)
        idb_leveldb_dst = os.path.join(
            profile_default,
            "IndexedDB",
            f"chrome-extension_{ext_id}_0.indexeddb.leveldb",
        )
        if (
            os.path.lexists(marker_path)
            or os.path.lexists(local_dst)
            or os.path.lexists(sync_dst)
            or os.path.lexists(idb_leveldb_dst)
        ):
            continue

        rel_candidates = [
            os.path.join("Local Extension Settings", ext_id),
            os.path.join("Sync Extension Settings", ext_id),
            os.path.join("IndexedDB", f"chrome-extension_{ext_id}_0.indexeddb.leveldb"),
            os.path.join("IndexedDB", f"chrome-extension_{ext_id}_0.indexeddb.blob"),
        ]
        seeded_any = False
        for rel_sub in rel_candidates:
            src_sub = os.path.join(tpl_ext_dir, rel_sub)
            if not os.path.isdir(src_sub) or os.path.islink(src_sub):
                continue
            dst_sub = os.path.join(profile_default, rel_sub)
            copy_storage_tree_skip_locks(src_sub, dst_sub, owner)
            seeded_any = True

        if seeded_any:
            ensure_dir(profile_default, owner)
            tmp_marker = f"{marker_path}.tmp.{os.getpid()}"
            with open(tmp_marker, "w", encoding="utf-8") as mf:
                json.dump({"id": ext_id, "seededAt": int(time.time())}, mf, separators=(",", ":"))
            try:
                os.chmod(tmp_marker, 0o644)
            except OSError:
                pass
            chown_best_effort(tmp_marker, owner)
            os.replace(tmp_marker, marker_path)
            chown_best_effort(marker_path, owner)

    return 0


if __name__ == "__main__":
    sys.exit(seed_extensions_from_templates())
# END_ANGE_EXT_SEED_PY
PYEXTSEED
  chown abc:abc /config /config/chrome-profile /config/chrome-profile/Default 2>/dev/null || true
fi

# BEGIN_ANGE_CHROME_PREFS_SH
# Idempotently align Chrome profile translate_blocked_languages and webkit.webprefs.fonts generic
# CJK defaults (equivalent to chrome://settings/fonts defaults; only applies to generic families or
# pages without font-family, never overriding website explicit font-family or @font-face).
configure_ange_chrome_prefs() {
  local prefs_file="${ANGE_CHROME_PREFS_FILE:-/config/chrome-profile/Default/Preferences}"
  if ! command -v python3 >/dev/null 2>&1; then
    return 0
  fi

  local prefs_dir
  prefs_dir="$(dirname "$prefs_file")"
  mkdir -p "$prefs_dir" 2>/dev/null || true
  if [ -z "${ANGE_CHROME_PREFS_FILE:-}" ]; then
    chown abc:abc /config /config/chrome-profile "$prefs_dir" 2>/dev/null || true
  else
    chown abc:abc "$prefs_dir" 2>/dev/null || true
  fi

  python3 - "$prefs_file" <<'PYEOF' || true
from __future__ import annotations
import json
import os
import shutil
import subprocess
import sys
import tempfile

path = sys.argv[1]
changed = False
if os.path.exists(path):
    if not os.path.isfile(path):
        sys.exit(0)
    try:
        with open(path, "r", encoding="utf-8") as f:
            raw_text = f.read()
        if not raw_text.strip():
            data = {}
            changed = True
        else:
            data = json.loads(raw_text)
    except Exception:
        sys.exit(0)
    if not isinstance(data, dict):
        sys.exit(0)
else:
    data = {}
    changed = True

blocked = data.get("translate_blocked_languages")
if not isinstance(blocked, list):
    blocked = []
    data["translate_blocked_languages"] = blocked
    changed = True
for code in ("zh-CN", "zh"):
    if code not in blocked:
        blocked.append(code)
        changed = True

raw_fb = os.environ.get("ANGE_FONT_FALLBACK", "")
clean_chars = [ch for ch in raw_fb if ord(ch) >= 32 and ord(ch) != 127]
fb = " ".join("".join(clean_chars).split())[:80] or "HarmonyOS Sans SC"

raw_latin = os.environ.get("ANGE_FONT_LATIN_FALLBACK", "")
clean_latin_chars = [ch for ch in raw_latin if ord(ch) >= 32 and ord(ch) != 127]
latin_fb = " ".join("".join(clean_latin_chars).split())[:80]

raw_mono = os.environ.get("ANGE_FONT_MONO_FALLBACK", "")
clean_mono_chars = [ch for ch in raw_mono if ord(ch) >= 32 and ord(ch) != 127]
mono_fb = " ".join("".join(clean_mono_chars).split())[:80]

serif_candidates = ["Songti SC", "SimSun", "Noto Serif SC", "Noto Serif CJK SC"]
serif_hans = "Noto Serif SC"
installed_map: dict[str, str] = {}
fc_list_bin = shutil.which("fc-list")
if fc_list_bin:
    try:
        fc_out = subprocess.check_output(
            [fc_list_bin, ":", "family"],
            stderr=subprocess.DEVNULL,
            text=True,
            errors="replace",
            timeout=5.0,
        )
        for line in fc_out.splitlines():
            for part in line.split(","):
                fam_name = part.replace("\\-", "-").strip()
                if fam_name:
                    installed_map.setdefault(fam_name.lower(), fam_name)
        if installed_map:
            for cand in serif_candidates:
                if cand.lower() in installed_map:
                    serif_hans = cand
                    break
    except Exception:
        pass

primary_sans = fb
if latin_fb:
    latin_candidates = [latin_fb]
    if latin_fb.lower() == "inter":
        latin_candidates.append("Inter Variable")
    elif latin_fb.lower() == "inter variable":
        latin_candidates.append("Inter")
    if installed_map:
        for cand in latin_candidates:
            matched = installed_map.get(cand.lower())
            if matched:
                primary_sans = matched
                break
    else:
        primary_sans = latin_fb

fixed_target = "Noto Sans Mono CJK SC"
mono_candidates: list[str] = []
if mono_fb:
    mono_candidates.append(mono_fb)
    if mono_fb.lower() == "jetbrains mono":
        mono_candidates.append("JetBrainsMono")
    elif mono_fb.lower() == "jetbrainsmono":
        mono_candidates.append("JetBrains Mono")
    elif mono_fb.lower() == "sf mono":
        mono_candidates.append(".SF NS Mono")
mono_candidates.extend(["SF Mono", ".SF NS Mono", "JetBrains Mono", "JetBrainsMono", "Liberation Mono", "Noto Sans Mono CJK SC"])
if installed_map:
    for cand in mono_candidates:
        matched = installed_map.get(cand.lower())
        if matched:
            fixed_target = matched
            break
elif mono_fb:
    fixed_target = mono_fb

webkit = data.get("webkit")
if not isinstance(webkit, dict):
    webkit = {}
    data["webkit"] = webkit
    changed = True
webprefs = webkit.get("webprefs")
if not isinstance(webprefs, dict):
    webprefs = {}
    webkit["webprefs"] = webprefs
    changed = True
fonts_pref = webprefs.get("fonts")
if not isinstance(fonts_pref, dict):
    fonts_pref = {}
    webprefs["fonts"] = fonts_pref
    changed = True

desired_fonts = {
    "standard": {"Zyyy": primary_sans, "Hans": primary_sans, "Hant": primary_sans},
    "sansserif": {"Zyyy": primary_sans, "Hans": primary_sans, "Hant": primary_sans},
    "serif": {"Hans": serif_hans, "Hant": serif_hans},
    "fixed": {"Zyyy": fixed_target, "Hans": fixed_target, "Hant": fixed_target},
}
for group_key, script_map in desired_fonts.items():
    cur_group = fonts_pref.get(group_key)
    if not isinstance(cur_group, dict):
        cur_group = {}
        fonts_pref[group_key] = cur_group
        changed = True
    for script_code, target_font in script_map.items():
        if cur_group.get(script_code) != target_font:
            cur_group[script_code] = target_font
            changed = True

if changed:
    # The profile can contain private user data. Keep the temporary file and
    # its atomic replacement owner-only, including while writing the JSON.
    tmp = None
    try:
        with tempfile.NamedTemporaryFile(
            mode="w", encoding="utf-8", dir=os.path.dirname(os.path.abspath(path)),
            prefix=".Preferences-", delete=False,
        ) as f:
            tmp = f.name
            json.dump(data, f, ensure_ascii=False)
        os.replace(tmp, path)
        tmp = None
    finally:
        if tmp is not None:
            os.unlink(tmp)
PYEOF
  if [ -f "$prefs_file" ]; then
    chown abc:abc "$prefs_file" 2>/dev/null || true
  fi
}

configure_ange_chrome_prefs
# END_ANGE_CHROME_PREFS_SH

# Optional cross-container CDP TCP forwarder (0.0.0.0:${CDP_PROXY_PORT} -> 127.0.0.1:9222).
# Pure Python 3 standard library asyncio implementation; exits cleanly on EADDRINUSE if already active.
VALID_CDP_PROXY_PORT=""
RAW_CDP_PROXY_PORT="${CDP_PROXY_PORT:-}"
if [ -n "$RAW_CDP_PROXY_PORT" ]; then
  case "$RAW_CDP_PROXY_PORT" in
    *[!0-9]*)
      VALID_CDP_PROXY_PORT=""
      ;;
    *)
      if [ "$RAW_CDP_PROXY_PORT" -ge 1024 ] && [ "$RAW_CDP_PROXY_PORT" -le 65535 ] && [ "$RAW_CDP_PROXY_PORT" -ne 9222 ]; then
        VALID_CDP_PROXY_PORT="$RAW_CDP_PROXY_PORT"
      fi
      ;;
  esac
fi

CDP_PROXY_SCRIPT="/tmp/ange-cdp-proxy.py"
if [ -n "$VALID_CDP_PROXY_PORT" ] && [ -x "/usr/bin/python3" ]; then
  cat > "$CDP_PROXY_SCRIPT" <<'PYPROXY'
#!/usr/bin/python3
import asyncio
import errno
import os
import signal
import sys

TARGET_HOST = "127.0.0.1"
TARGET_PORT = 9222
LOG_FILE = "/tmp/ange-cdp-proxy.log"
MAX_LOG_BYTES = 262144


def log_line(msg: str) -> None:
    try:
        if os.path.exists(LOG_FILE) and os.path.getsize(LOG_FILE) > MAX_LOG_BYTES:
            with open(LOG_FILE, "w", encoding="utf-8") as f:
                f.write("[truncated]\n")
        with open(LOG_FILE, "a", encoding="utf-8") as f:
            f.write(msg + "\n")
    except Exception:
        pass


async def pipe_stream(reader: asyncio.StreamReader, writer: asyncio.StreamWriter) -> None:
    try:
        while True:
            chunk = await reader.read(65536)
            if not chunk:
                break
            writer.write(chunk)
            await writer.drain()
    except Exception:
        pass
    finally:
        try:
            writer.close()
            await writer.wait_closed()
        except Exception:
            pass


async def connect_upstream_with_retry() -> tuple[asyncio.StreamReader, asyncio.StreamWriter]:
    last_err = None
    for delay in (0.0, 0.08, 0.16, 0.3):
        if delay > 0:
            await asyncio.sleep(delay)
        try:
            return await asyncio.wait_for(
                asyncio.open_connection(TARGET_HOST, TARGET_PORT),
                timeout=2.0,
            )
        except Exception as exc:
            last_err = exc
    raise last_err if last_err else OSError("upstream 127.0.0.1:9222 unreachable")


async def handle_client(client_reader: asyncio.StreamReader, client_writer: asyncio.StreamWriter) -> None:
    try:
        up_reader, up_writer = await connect_upstream_with_retry()
    except Exception:
        try:
            client_writer.close()
            await client_writer.wait_closed()
        except Exception:
            pass
        return

    await asyncio.gather(
        pipe_stream(client_reader, up_writer),
        pipe_stream(up_reader, client_writer),
        return_exceptions=True,
    )


async def serve(listen_port: int) -> int:
    stop_event = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGTERM, signal.SIGINT):
        try:
            loop.add_signal_handler(sig, stop_event.set)
        except NotImplementedError:
            pass

    try:
        server = await asyncio.start_server(
            handle_client,
            host="0.0.0.0",
            port=listen_port,
            reuse_address=True,
            backlog=128,
        )
    except OSError as exc:
        if exc.errno == errno.EADDRINUSE:
            return 0
        log_line(f"bind 0.0.0.0:{listen_port} failed: {exc}")
        return 1

    log_line(f"cdp tcp proxy listening on 0.0.0.0:{listen_port} -> 127.0.0.1:9222")
    async with server:
        await stop_event.wait()
    return 0


def main() -> int:
    if len(sys.argv) < 2:
        return 1
    port = int(sys.argv[1])
    return asyncio.run(serve(port))


if __name__ == "__main__":
    sys.exit(main())
PYPROXY
  chmod 0755 "$CDP_PROXY_SCRIPT"
  nohup /usr/bin/python3 "$CDP_PROXY_SCRIPT" "$VALID_CDP_PROXY_PORT" >/dev/null 2>&1 </dev/null &
fi

# Low-latency PulseAudio silence anchor (/tmp/ange-audio-anchor.py):
# Keeps Selkies' module-null-sink ("output", 48000Hz / s16le / 2ch) in RUNNING state with a 20ms
# all-zero stream (--latency-msec=20, keeping null-sink configured latency at ~5000 usec instead of
# 500 usec high-frequency wakeups: ~5.0% PulseAudio / ~4.1% Selkies CPU while silent, 0 network
# packets while silent via Selkies pcmflux silence gate, and no 2000ms IDLE buffer).
AUDIO_ANCHOR_SCRIPT="/tmp/ange-audio-anchor.py"
if [ -x "/usr/bin/python3" ]; then
  cat > "$AUDIO_ANCHOR_SCRIPT" <<'PYAUDIO'
#!/usr/bin/python3
# BEGIN_ANGE_AUDIO_ANCHOR_PY
import errno
import fcntl
import os
import select
import shutil
import signal
import subprocess
import sys
import threading
import time

LOCK_FD = None


def resolve_executable(cmd_or_path):
    if not cmd_or_path:
        return None
    if "/" in cmd_or_path:
        if os.path.isfile(cmd_or_path) and os.access(cmd_or_path, os.X_OK):
            return cmd_or_path
        return None
    return shutil.which(cmd_or_path)


def acquire_single_instance_lock(lock_path: str) -> bool:
    global LOCK_FD
    fd = None
    try:
        lock_dir = os.path.dirname(os.path.abspath(lock_path))
        if lock_dir:
            os.makedirs(lock_dir, exist_ok=True)
        try:
            fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o666)
        except PermissionError:
            fd = os.open(lock_path, os.O_RDWR)
        try:
            os.fchmod(fd, 0o666)
        except OSError:
            pass
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        LOCK_FD = fd
        return True
    except OSError as exc:
        if fd is not None:
            try:
                os.close(fd)
            except OSError:
                pass
        if exc.errno in (errno.EACCES, errno.EAGAIN, errno.EWOULDBLOCK):
            return False
        return False


def _force_kill_proc(proc: subprocess.Popen) -> None:
    try:
        if proc.poll() is None:
            proc.kill()
    except OSError:
        pass


def stop_child(proc, wait_sec=0.35):
    if proc is None:
        return
    try:
        if proc.poll() is None:
            try:
                proc.terminate()
            except OSError:
                pass
            try:
                proc.wait(timeout=wait_sec)
            except subprocess.TimeoutExpired:
                try:
                    proc.kill()
                except OSError:
                    pass
                try:
                    proc.wait(timeout=0.2)
                except subprocess.TimeoutExpired:
                    pass
        else:
            try:
                proc.wait(timeout=0.05)
            except subprocess.TimeoutExpired:
                pass
    except OSError:
        pass


def main() -> int:
    lock_path = os.environ.get("ANGE_AUDIO_ANCHOR_LOCK_FILE", "").strip() or "/tmp/ange-audio-anchor.lock"
    if not acquire_single_instance_lock(lock_path):
        return 0

    pactl_bin = resolve_executable(os.environ.get("ANGE_AUDIO_ANCHOR_PACTL", "").strip() or "pactl")
    pacat_bin = resolve_executable(os.environ.get("ANGE_AUDIO_ANCHOR_PACAT", "").strip() or "pacat")
    zero_file = os.environ.get("ANGE_AUDIO_ANCHOR_ZERO_FILE", "").strip() or "/dev/zero"
    if not pactl_bin or not pacat_bin or not os.path.exists(zero_file):
        return 0

    runtime_dir = (
        os.environ.get("ANGE_AUDIO_ANCHOR_RUNTIME_DIR", "").strip()
        or os.environ.get("XDG_RUNTIME_DIR", "").strip()
        or "/config/.XDG"
    )
    target_sink = os.environ.get("ANGE_AUDIO_ANCHOR_SINK", "").strip() or "output"
    skip_sock_wait = os.environ.get("ANGE_AUDIO_ANCHOR_SKIP_SOCK_WAIT", "").strip() == "1"
    pulse_sock = os.path.join(runtime_dir, "pulse", "native")

    child_env = os.environ.copy()
    child_env["XDG_RUNTIME_DIR"] = runtime_dir

    wake_r, wake_w = os.pipe()
    os.set_blocking(wake_r, False)
    os.set_blocking(wake_w, False)

    stop_requested = False
    active_proc = None

    def on_signal(_signum: int, _frame) -> None:
        nonlocal stop_requested
        stop_requested = True
        try:
            os.write(wake_w, b"\x01")
        except OSError:
            pass
        proc = active_proc
        if proc is not None and proc.poll() is None:
            try:
                proc.terminate()
            except OSError:
                pass
            killer = threading.Timer(0.35, _force_kill_proc, args=(proc,))
            killer.daemon = True
            killer.start()

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)

    def drain_wake_pipe() -> None:
        while True:
            try:
                if not os.read(wake_r, 64):
                    break
            except BlockingIOError:
                break
            except OSError:
                break

    def sleep_interruptible(sec: float) -> None:
        if stop_requested or sec <= 0:
            return
        try:
            select.select([wake_r], [], [], sec)
        except OSError:
            pass
        if not stop_requested:
            drain_wake_pipe()

    def check_sink_exists() -> tuple[bool, bool]:
        nonlocal active_proc
        proc = None
        try:
            proc = subprocess.Popen(
                [pactl_bin, "list", "sinks", "short"],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                env=child_env,
                text=True,
                errors="replace",
                close_fds=True,
            )
            active_proc = proc
            if stop_requested:
                stop_child(proc)
                return False, False
            out, _ = proc.communicate(timeout=3.0)
        except (OSError, subprocess.TimeoutExpired):
            stop_child(proc)
            return False, False
        finally:
            if active_proc is proc:
                active_proc = None

        if proc.returncode != 0:
            return False, False
        for line in out.splitlines():
            parts = line.split()
            if len(parts) >= 2 and parts[1] == target_sink:
                return True, True
        return True, False

    def wait_for_sink_event(timeout_sec: float = 3.0) -> tuple[bool, float]:
        nonlocal active_proc
        started = time.monotonic()
        deadline = started + timeout_sec
        proc = None
        saw_sink = False
        try:
            proc = subprocess.Popen(
                [pactl_bin, "subscribe"],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.PIPE,
                stderr=subprocess.DEVNULL,
                env=child_env,
                close_fds=True,
            )
            active_proc = proc
            if stop_requested or proc.stdout is None:
                return False, time.monotonic() - started

            sub_fd = proc.stdout.fileno()
            buf = b""
            while not stop_requested:
                rem = deadline - time.monotonic()
                if rem <= 0:
                    break
                try:
                    readable, _, _ = select.select([sub_fd, wake_r], [], [], rem)
                except OSError:
                    break
                if stop_requested or wake_r in readable:
                    break
                if sub_fd not in readable:
                    break
                try:
                    chunk = os.read(sub_fd, 4096)
                except OSError:
                    break
                if not chunk:
                    if b"sink" in buf.lower():
                        saw_sink = True
                    break
                buf += chunk
                while b"\n" in buf:
                    line, buf = buf.split(b"\n", 1)
                    if b"sink" in line.lower():
                        saw_sink = True
                        break
                if saw_sink:
                    break
        except OSError:
            pass
        finally:
            stop_child(proc)
            if active_proc is proc:
                active_proc = None
        return saw_sink, time.monotonic() - started

    def run_pacat_anchor() -> None:
        nonlocal active_proc
        proc = None
        try:
            proc = subprocess.Popen(
                [
                    pacat_bin,
                    "--playback",
                    f"--device={target_sink}",
                    "--raw",
                    "--format=s16le",
                    "--rate=48000",
                    "--channels=2",
                    "--latency-msec=20",
                    "--client-name=ange-audio-anchor",
                    zero_file,
                ],
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                env=child_env,
                close_fds=True,
            )
            active_proc = proc
            if stop_requested:
                stop_child(proc)
                return
            proc.wait()
        except OSError:
            pass
        finally:
            stop_child(proc)
            if active_proc is proc:
                active_proc = None

    try:
        while not stop_requested:
            if not skip_sock_wait and not os.path.exists(pulse_sock):
                sleep_interruptible(0.3)
                continue

            pactl_ok, sink_exists = check_sink_exists()
            if stop_requested:
                break
            if not pactl_ok:
                sleep_interruptible(0.5)
                continue

            if sink_exists:
                run_pacat_anchor()
                if not stop_requested:
                    sleep_interruptible(0.5)
                continue

            saw_sink, elapsed = wait_for_sink_event(3.0)
            if not stop_requested and not saw_sink and elapsed < 0.1:
                sleep_interruptible(0.3)
    finally:
        stop_child(active_proc)
        for fd in (wake_r, wake_w):
            try:
                os.close(fd)
            except OSError:
                pass
    return 0


if __name__ == "__main__":
    sys.exit(main())
# END_ANGE_AUDIO_ANCHOR_PY
PYAUDIO
  chmod 0755 "$AUDIO_ANCHOR_SCRIPT"
  if command -v su >/dev/null 2>&1 && id -u abc >/dev/null 2>&1; then
    su -s /bin/sh abc -c 'nohup /usr/bin/python3 /tmp/ange-audio-anchor.py >/dev/null 2>&1 </dev/null &' 2>/dev/null || true
  fi
fi

# Authenticated in-container Chrome --app window launcher & extension template service (/tmp/ange-app-launcher.py):
# Listens on 0.0.0.0:${APP_LAUNCHER_PORT} inside ange-chrome-net (zero host port exposure),
# serves loopback-only GET /blank, and handles X-AnGe-Launcher-Token protected GET /health,
# POST /launch-app, GET /extension-options, POST /snapshot-extension-templates, plus source auto-snapshot.
VALID_APP_LAUNCHER_PORT=""
RAW_APP_LAUNCHER_PORT="${APP_LAUNCHER_PORT:-}"
RAW_APP_LAUNCHER_TOKEN="${APP_LAUNCHER_TOKEN:-}"
if [ -n "$RAW_APP_LAUNCHER_PORT" ] && [ -n "$RAW_APP_LAUNCHER_TOKEN" ]; then
  case "$RAW_APP_LAUNCHER_PORT" in
    *[!0-9]*)
      VALID_APP_LAUNCHER_PORT=""
      ;;
    *)
      if [ "$RAW_APP_LAUNCHER_PORT" -ge 1024 ] && [ "$RAW_APP_LAUNCHER_PORT" -le 65535 ] && [ "$RAW_APP_LAUNCHER_PORT" -ne 9222 ] && [ "$RAW_APP_LAUNCHER_PORT" != "$VALID_CDP_PROXY_PORT" ]; then
        VALID_APP_LAUNCHER_PORT="$RAW_APP_LAUNCHER_PORT"
      fi
      ;;
  esac
fi

APP_LAUNCHER_SCRIPT="/tmp/ange-app-launcher.py"
APP_LAUNCHER_CFG="/tmp/.ange-app-launcher.json"
if [ -n "$VALID_APP_LAUNCHER_PORT" ] && [ -x "/usr/bin/python3" ]; then
  (
    umask 077
    APP_LAUNCHER_CFG_OUT="$APP_LAUNCHER_CFG" \
    APP_LAUNCHER_PORT_VAL="$VALID_APP_LAUNCHER_PORT" \
    APP_LAUNCHER_TOKEN_VAL="$RAW_APP_LAUNCHER_TOKEN" \
    ANGE_EXT_TEMPLATE_ROLE_VAL="$EXT_TEMPLATE_ROLE" \
    /usr/bin/python3 - <<'PYAPPCFG'
import json, os
cfg_path = os.environ["APP_LAUNCHER_CFG_OUT"]
payload = {
    "port": int(os.environ["APP_LAUNCHER_PORT_VAL"]),
    "token": os.environ["APP_LAUNCHER_TOKEN_VAL"],
    "extTemplateRole": os.environ.get("ANGE_EXT_TEMPLATE_ROLE_VAL", "").strip(),
}
tmp_path = cfg_path + ".tmp"
with open(tmp_path, "w", encoding="utf-8") as f:
    json.dump(payload, f)
os.chmod(tmp_path, 0o600)
os.replace(tmp_path, cfg_path)
PYAPPCFG
  ) || true
  chmod 0600 "$APP_LAUNCHER_CFG" 2>/dev/null || true
  chown abc:abc "$APP_LAUNCHER_CFG" 2>/dev/null || true

  cat > "$APP_LAUNCHER_SCRIPT" <<'PYAPPLAUNCHER'
#!/usr/bin/python3
# BEGIN_ANGE_APP_LAUNCHER_PY
from __future__ import annotations
import errno
import fcntl
import hmac
import http.server
import json
import os
import re
import secrets
import select
import shutil
import signal
import socket
import socketserver
import struct
import subprocess
import sys
import threading
import time
import urllib.parse
import urllib.request

LOCK_FD = None
NONCE_RE = re.compile(r"^[a-zA-Z0-9_-]{8,64}$")
EXT_ID_RE = re.compile(r"^[a-p]{32}$")
LOOPBACK_HOSTS = ("127.0.0.1", "::1", "::ffff:127.0.0.1")

WL_DISPLAY_ID = 1
WL_REGISTRY_ID = 2
WL_DISPLAY_SYNC_OP = 0
WL_DISPLAY_GET_REGISTRY_OP = 1
WL_DISPLAY_ERROR_EVENT = 0
WL_REGISTRY_BIND_OP = 0
WL_REGISTRY_GLOBAL_EVENT = 0
WL_CALLBACK_DONE_EVENT = 0
ZWLR_TOPLEVEL_MGR_IFACE = "zwlr_foreign_toplevel_manager_v1"
WL_SEAT_IFACE = "wl_seat"
ZWLR_MGR_TOPLEVEL_EVENT = 0
ZWLR_HANDLE_TITLE_EVENT = 0
ZWLR_HANDLE_APP_ID_EVENT = 1
ZWLR_HANDLE_STATE_EVENT = 4
ZWLR_HANDLE_DONE_EVENT = 5
ZWLR_HANDLE_CLOSED_EVENT = 6
ZWLR_HANDLE_SET_MAXIMIZED_OP = 0
ZWLR_HANDLE_UNSET_MINIMIZED_OP = 3
ZWLR_HANDLE_ACTIVATE_OP = 4


def wl_pack_uint32(val: int) -> bytes:
    return struct.pack("<I", val & 0xFFFFFFFF)


def wl_pack_string(s: str) -> bytes:
    raw = s.encode("utf-8") + b"\x00"
    pad = (4 - (len(raw) % 4)) % 4
    return struct.pack("<I", len(raw)) + raw + (b"\x00" * pad)


def wl_pack_msg(obj_id: int, opcode: int, payload: bytes = b"") -> bytes:
    size = 8 + len(payload)
    return struct.pack("<II", obj_id & 0xFFFFFFFF, ((size & 0xFFFF) << 16) | (opcode & 0xFFFF)) + payload


def wl_pack_registry_bind(registry_id: int, name: int, interface: str, version: int, new_id: int) -> bytes:
    payload = (
        wl_pack_uint32(name)
        + wl_pack_string(interface)
        + wl_pack_uint32(version)
        + wl_pack_uint32(new_id)
    )
    return wl_pack_msg(registry_id, WL_REGISTRY_BIND_OP, payload)


def wl_unpack_string(buf: bytes, offset: int = 0) -> tuple[str, int]:
    if offset + 4 > len(buf):
        return "", len(buf)
    (length,) = struct.unpack_from("<I", buf, offset)
    pos = offset + 4
    if length == 0:
        return "", pos
    aligned = ((length + 3) // 4) * 4
    raw_bytes = buf[pos : min(len(buf), pos + length)]
    if raw_bytes.endswith(b"\x00"):
        raw_bytes = raw_bytes[:-1]
    return raw_bytes.decode("utf-8", "replace"), min(len(buf), pos + aligned)


def wl_unpack_uint32_array(buf: bytes, offset: int = 0) -> tuple[list[int], int]:
    if offset + 4 > len(buf):
        return [], len(buf)
    (nbytes,) = struct.unpack_from("<I", buf, offset)
    pos = offset + 4
    aligned = ((nbytes + 3) // 4) * 4
    count = min(nbytes // 4, max(0, (len(buf) - pos) // 4))
    if count <= 0:
        return [], min(len(buf), pos + aligned)
    vals = list(struct.unpack_from(f"<{count}I", buf, pos))
    return vals, min(len(buf), pos + aligned)


def wl_parse_frames(rx_buf: bytearray) -> list[tuple[int, int, bytes]]:
    frames: list[tuple[int, int, bytes]] = []
    while len(rx_buf) >= 8:
        obj_id, size_op = struct.unpack_from("<II", rx_buf, 0)
        size = (size_op >> 16) & 0xFFFF
        opcode = size_op & 0xFFFF
        if size < 8:
            rx_buf.clear()
            break
        if len(rx_buf) < size:
            break
        payload = bytes(rx_buf[8:size])
        del rx_buf[:size]
        frames.append((obj_id, opcode, payload))
    return frames


def resolve_wayland_socket_path(explicit_path: str = "") -> str:
    override = (explicit_path or os.environ.get("ANGE_WAYLAND_SOCKET", "")).strip()
    if override:
        return override
    xdg_dir = os.environ.get("XDG_RUNTIME_DIR", "/config/.XDG").strip() or "/config/.XDG"
    wl_disp = os.environ.get("WAYLAND_DISPLAY", "wayland-0").strip() or "wayland-0"
    primary = os.path.join(xdg_dir, wl_disp)
    if os.path.exists(primary):
        return primary
    return "/config/.XDG/wayland-0"


def _wayland_app_id_tier(app_id: str) -> int:
    clean = (app_id or "").strip().lower()
    if not clean:
        return 0
    if "chrome" in clean or "chromium" in clean:
        return 2
    return 1


def select_matching_wayland_toplevel(
    toplevels: dict[int, dict],
    match_token: str,
    want_title: str,
    allow_dirty: bool = False,
) -> tuple[int, str] | None:
    tok = (match_token or "").strip()
    clean_want = (want_title or "").strip()
    if not tok and not clean_want:
        return None

    best_key: tuple[int, int, int] | None = None
    best_match: tuple[int, str] | None = None

    for idx, (hid, entry) in enumerate(toplevels.items()):
        if entry.get("closed"):
            continue
        if not allow_dirty and (not entry.get("ready") or entry.get("dirty")):
            continue
        cur_title = str(entry.get("title", "") or "")
        app_tier = _wayland_app_id_tier(str(entry.get("app_id", "") or ""))

        if tok:
            if tok not in cur_title:
                continue
            title_tier = 4
        else:
            if cur_title == clean_want:
                title_tier = 3
            elif cur_title.startswith(clean_want + " - "):
                title_tier = 2
            elif clean_want in cur_title:
                title_tier = 1
            else:
                continue

        cand_key = (app_tier, title_tier, idx)
        if best_key is None or cand_key > best_key:
            best_key = cand_key
            best_match = (hid, cur_title)

    return best_match


def connect_wayland_socket(sock_path: str, timeout_sec: float) -> socket.socket:
    sock = socket.socket(socket.AF_UNIX, socket.SOCK_STREAM)
    try:
        sock.settimeout(max(0.015, timeout_sec))
        sock.connect(sock_path)
        return sock
    except Exception:
        try:
            sock.close()
        except OSError:
            pass
        raise


def wayland_raise_window(
    match_token: str = "",
    title: str = "",
    timeout_ms: int = 180,
    socket_path: str = "",
) -> dict:
    try:
        clamped_ms = int(timeout_ms)
    except (TypeError, ValueError):
        clamped_ms = 180
    clamped_ms = max(20, min(1000, clamped_ms))

    tok = (match_token or "").strip()
    want_title = (title or "").strip()
    if not tok and not want_title:
        return {"ok": True, "raised": False}

    sock_path = resolve_wayland_socket_path(socket_path)
    if not sock_path or not os.path.exists(sock_path):
        return {"ok": True, "raised": False}

    deadline = time.monotonic() + (clamped_ms / 1000.0)
    sock: socket.socket | None = None
    try:
        rem = deadline - time.monotonic()
        if rem <= 0:
            return {"ok": True, "raised": False}
        sock = connect_wayland_socket(sock_path, rem)
        sock.setblocking(False)

        init_sync_cb_id = 3
        next_client_id = 4
        sock.sendall(
            wl_pack_msg(WL_DISPLAY_ID, WL_DISPLAY_GET_REGISTRY_OP, wl_pack_uint32(WL_REGISTRY_ID))
            + wl_pack_msg(WL_DISPLAY_ID, WL_DISPLAY_SYNC_OP, wl_pack_uint32(init_sync_cb_id))
        )

        rx_buf = bytearray()
        init_sync_done = False
        enum_sync_cb_id = 0
        enum_sync_done = False
        final_sync_cb_id = 0
        sync_deadline = deadline
        mgr_global: tuple[int, int] | None = None
        seat_global: tuple[int, int] | None = None
        mgr_id = 0
        seat_id = 0
        toplevels: dict[int, dict] = {}
        matched_title = ""

        def send_raise_commands(target_hid: int, target_title: str) -> None:
            nonlocal final_sync_cb_id, next_client_id, matched_title, sync_deadline
            matched_title = target_title
            final_sync_cb_id = next_client_id
            next_client_id += 1
            tx = bytearray()
            tx += wl_pack_msg(target_hid, ZWLR_HANDLE_UNSET_MINIMIZED_OP)
            tx += wl_pack_msg(target_hid, ZWLR_HANDLE_SET_MAXIMIZED_OP)
            if seat_id != 0:
                tx += wl_pack_msg(target_hid, ZWLR_HANDLE_ACTIVATE_OP, wl_pack_uint32(seat_id))
            tx += wl_pack_msg(WL_DISPLAY_ID, WL_DISPLAY_SYNC_OP, wl_pack_uint32(final_sync_cb_id))
            sock.sendall(tx)
            sync_deadline = max(deadline, time.monotonic() + 0.12)

        while True:
            cur_limit = sync_deadline if final_sync_cb_id != 0 else deadline
            wait_sec = cur_limit - time.monotonic()
            if wait_sec <= 0:
                if final_sync_cb_id == 0 and enum_sync_done:
                    hit = select_matching_wayland_toplevel(toplevels, tok, want_title, allow_dirty=True)
                    if hit is not None:
                        send_raise_commands(hit[0], hit[1])
                        continue
                break

            try:
                readable, _, _ = select.select([sock], [], [], wait_sec)
            except OSError:
                break
            if not readable:
                continue

            try:
                chunk = sock.recv(65536)
            except BlockingIOError:
                continue
            except OSError:
                break
            if not chunk:
                break

            rx_buf += chunk
            for obj_id, opcode, payload in wl_parse_frames(rx_buf):
                if obj_id == WL_DISPLAY_ID and opcode == WL_DISPLAY_ERROR_EVENT:
                    return {"ok": True, "raised": False}

                if obj_id == WL_REGISTRY_ID and opcode == WL_REGISTRY_GLOBAL_EVENT and len(payload) >= 12:
                    (g_name,) = struct.unpack_from("<I", payload, 0)
                    iface, next_off = wl_unpack_string(payload, 4)
                    if next_off + 4 <= len(payload):
                        (g_ver,) = struct.unpack_from("<I", payload, next_off)
                        if iface == ZWLR_TOPLEVEL_MGR_IFACE and mgr_global is None:
                            mgr_global = (g_name, min(max(1, g_ver), 3))
                        elif iface == WL_SEAT_IFACE and seat_global is None:
                            seat_global = (g_name, min(max(1, g_ver), 7))

                elif obj_id == init_sync_cb_id and opcode == WL_CALLBACK_DONE_EVENT and not init_sync_done:
                    init_sync_done = True
                    if mgr_global is None:
                        return {"ok": True, "raised": False}
                    tx = bytearray()
                    mgr_id = next_client_id
                    next_client_id += 1
                    tx += wl_pack_registry_bind(
                        WL_REGISTRY_ID,
                        mgr_global[0],
                        ZWLR_TOPLEVEL_MGR_IFACE,
                        mgr_global[1],
                        mgr_id,
                    )
                    if seat_global is not None:
                        seat_id = next_client_id
                        next_client_id += 1
                        tx += wl_pack_registry_bind(
                            WL_REGISTRY_ID,
                            seat_global[0],
                            WL_SEAT_IFACE,
                            seat_global[1],
                            seat_id,
                        )
                    enum_sync_cb_id = next_client_id
                    next_client_id += 1
                    tx += wl_pack_msg(WL_DISPLAY_ID, WL_DISPLAY_SYNC_OP, wl_pack_uint32(enum_sync_cb_id))
                    sock.sendall(tx)

                elif mgr_id != 0 and obj_id == mgr_id and opcode == ZWLR_MGR_TOPLEVEL_EVENT and len(payload) >= 4:
                    (hid,) = struct.unpack_from("<I", payload, 0)
                    toplevels[hid] = {
                        "title": "",
                        "app_id": "",
                        "states": [],
                        "ready": False,
                        "dirty": False,
                        "closed": False,
                    }

                elif obj_id in toplevels:
                    entry = toplevels[obj_id]
                    if opcode == ZWLR_HANDLE_TITLE_EVENT:
                        t_val, _ = wl_unpack_string(payload, 0)
                        entry["title"] = t_val
                        entry["dirty"] = True
                    elif opcode == ZWLR_HANDLE_APP_ID_EVENT:
                        a_val, _ = wl_unpack_string(payload, 0)
                        entry["app_id"] = a_val
                        entry["dirty"] = True
                    elif opcode == ZWLR_HANDLE_STATE_EVENT:
                        st_vals, _ = wl_unpack_uint32_array(payload, 0)
                        entry["states"] = st_vals
                        entry["dirty"] = True
                    elif opcode == ZWLR_HANDLE_DONE_EVENT:
                        entry["ready"] = True
                        entry["dirty"] = False
                    elif opcode == ZWLR_HANDLE_CLOSED_EVENT:
                        entry["closed"] = True

                elif enum_sync_cb_id != 0 and obj_id == enum_sync_cb_id and opcode == WL_CALLBACK_DONE_EVENT:
                    enum_sync_done = True

                elif final_sync_cb_id != 0 and obj_id == final_sync_cb_id and opcode == WL_CALLBACK_DONE_EVENT:
                    return {"ok": True, "raised": True, "matchedTitle": matched_title}

            if enum_sync_done and final_sync_cb_id == 0:
                hit = select_matching_wayland_toplevel(toplevels, tok, want_title, allow_dirty=False)
                if hit is not None:
                    send_raise_commands(hit[0], hit[1])

        return {"ok": True, "raised": False}
    except Exception:
        return {"ok": True, "raised": False}
    finally:
        if sock is not None:
            try:
                sock.close()
            except OSError:
                pass


def acquire_single_instance_lock(lock_path: str) -> bool:
    global LOCK_FD
    fd = None
    try:
        lock_dir = os.path.dirname(os.path.abspath(lock_path))
        if lock_dir:
            os.makedirs(lock_dir, exist_ok=True)
        try:
            fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o666)
        except PermissionError:
            fd = os.open(lock_path, os.O_RDWR)
        try:
            os.fchmod(fd, 0o666)
        except OSError:
            pass
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        LOCK_FD = fd
        return True
    except OSError as exc:
        if fd is not None:
            try:
                os.close(fd)
            except OSError:
                pass
        if exc.errno in (errno.EACCES, errno.EAGAIN, errno.EWOULDBLOCK):
            return False
        return False


def _read_launcher_cfg_file() -> dict:
    cfg_path = os.environ.get("ANGE_APP_LAUNCHER_CONFIG", "").strip() or "/tmp/.ange-app-launcher.json"
    try:
        with open(cfg_path, "r", encoding="utf-8") as f:
            loaded = json.load(f)
            if isinstance(loaded, dict):
                return loaded
    except Exception:
        pass
    return {}


def load_launcher_config() -> tuple[int, str]:
    cfg_data = _read_launcher_cfg_file()
    raw_port = os.environ.get("APP_LAUNCHER_PORT", "").strip()
    raw_token = os.environ.get("APP_LAUNCHER_TOKEN", "").strip()
    if raw_port and raw_token:
        try:
            return int(raw_port), raw_token
        except ValueError:
            pass

    try:
        return int(cfg_data.get("port", 0)), str(cfg_data.get("token", "")).strip()
    except Exception:
        return 0, ""


def load_ext_template_role() -> str:
    env_role = os.environ.get("ANGE_EXT_TEMPLATE_ROLE", "").strip()
    if env_role:
        return env_role
    cfg_data = _read_launcher_cfg_file()
    return str(cfg_data.get("extTemplateRole", "")).strip()


def clean_manifest_rel_path(raw) -> str:
    if not isinstance(raw, str):
        return ""
    s = raw.strip()
    if not s or "\\" in s:
        return ""
    for ch in s:
        o = ord(ch)
        if o <= 0x20 or o == 0x7F:
            return ""
    sp = urllib.parse.urlsplit(s)
    if sp.scheme or sp.netloc:
        return ""
    rel_path = sp.path.lstrip("/")
    if not rel_path:
        return ""
    lower_path = rel_path.lower()
    if "%2e" in lower_path or "%2f" in lower_path or "%5c" in lower_path or "%00" in lower_path:
        return ""
    segs = rel_path.rstrip("/").split("/")
    if not segs:
        return ""
    for seg in segs:
        if not seg or seg in (".", ".."):
            return ""
    out = rel_path
    if sp.query:
        out += "?" + sp.query
    if sp.fragment:
        out += "#" + sp.fragment
    return out


def version_sort_key(ver_name: str) -> tuple[tuple[int, ...], str]:
    nums = tuple(int(p) for p in re.split(r"[^0-9]+", ver_name) if p)
    return (nums, ver_name)


def resolve_extension_options(user_data_dir: str, ext_id: str) -> dict:
    fallback_url = f"chrome://extensions/?id={ext_id}"
    ext_root = os.path.join(user_data_dir, "Default", "Extensions", ext_id)
    if not os.path.isdir(ext_root):
        return {"ok": True, "installed": False, "url": fallback_url, "kind": "fallback"}

    try:
        ver_dirs = [
            d
            for d in os.listdir(ext_root)
            if os.path.isfile(os.path.join(ext_root, d, "manifest.json"))
        ]
    except OSError:
        ver_dirs = []

    if not ver_dirs:
        return {"ok": True, "installed": False, "url": fallback_url, "kind": "fallback"}

    ver_dirs.sort(key=version_sort_key)
    for ver in reversed(ver_dirs):
        manifest_path = os.path.join(ext_root, ver, "manifest.json")
        try:
            with open(manifest_path, "r", encoding="utf-8-sig") as f:
                manifest = json.load(f)
        except Exception:
            continue
        if not isinstance(manifest, dict):
            continue

        opt_page = clean_manifest_rel_path(manifest.get("options_page"))
        if opt_page:
            return {
                "ok": True,
                "installed": True,
                "url": f"chrome-extension://{ext_id}/{opt_page}",
                "kind": "options_page",
            }

        opt_ui = manifest.get("options_ui")
        if isinstance(opt_ui, dict):
            opt_ui_page = clean_manifest_rel_path(opt_ui.get("page"))
            if opt_ui_page:
                return {
                    "ok": True,
                    "installed": True,
                    "url": f"chrome-extension://{ext_id}/{opt_ui_page}",
                    "kind": "options_ui",
                }

        for act_key in ("action", "browser_action"):
            act_obj = manifest.get(act_key)
            if isinstance(act_obj, dict):
                popup_page = clean_manifest_rel_path(act_obj.get("default_popup"))
                if popup_page:
                    return {
                        "ok": True,
                        "installed": True,
                        "url": f"chrome-extension://{ext_id}/{popup_page}",
                        "kind": "popup",
                    }

        return {"ok": True, "installed": True, "url": fallback_url, "kind": "fallback"}

    return {"ok": True, "installed": False, "url": fallback_url, "kind": "fallback"}


MAX_EXTENSION_ICON_BYTES = 512 * 1024


def _detect_safe_extension_icon_mime(raw: bytes) -> str:
    if not raw or len(raw) > MAX_EXTENSION_ICON_BYTES:
        return ""
    if len(raw) >= 8 and raw[:8] == b"\x89PNG\r\n\x1a\n":
        return "image/png"
    if len(raw) >= 12 and raw[:4] == b"RIFF" and raw[8:12] == b"WEBP":
        return "image/webp"
    if len(raw) >= 3 and raw[:3] == b"\xff\xd8\xff":
        return "image/jpeg"
    if len(raw) >= 6 and raw[:6] in (b"GIF87a", b"GIF89a"):
        return "image/gif"
    # Safe standalone SVG validation (reject scripts/event handlers/HTML)
    trimmed = raw.lstrip(b"\xef\xbb\xbf").strip()
    if len(trimmed) >= 12:
        try:
            lower = trimmed.decode("utf-8", errors="strict").lower()
        except UnicodeDecodeError:
            lower = ""
        if lower:
            forbidden = (
                "<!doctype html",
                "<html",
                "<script",
                "javascript:",
                "vbscript:",
                "<foreignobject",
                "onload=",
                "onerror=",
                "onclick=",
                "onmouseover=",
            )
            if not any(tok in lower for tok in forbidden):
                cur = lower
                while True:
                    cur = cur.lstrip()
                    if cur.startswith("<?xml"):
                        end = cur.find("?>")
                        if end < 0:
                            cur = ""
                            break
                        cur = cur[end + 2 :]
                        continue
                    if cur.startswith("<!--"):
                        end = cur.find("-->")
                        if end < 0:
                            cur = ""
                            break
                        cur = cur[end + 3 :]
                        continue
                    if cur.startswith("<!doctype svg"):
                        end = cur.find(">")
                        if end < 0:
                            cur = ""
                            break
                        cur = cur[end + 1 :]
                        continue
                    break
                if cur.startswith("<svg") and (len(cur) == 4 or cur[4] in (" ", "\t", "\r", "\n", ">", "/")):
                    return "image/svg+xml"
    return ""


def _collect_icon_dict_paths(obj) -> list[str]:
    if isinstance(obj, str):
        clean = clean_manifest_rel_path(obj)
        return [clean] if clean else []
    if not isinstance(obj, dict):
        return []
    sized: list[tuple[int, str]] = []
    unsized: list[str] = []
    for k, v in obj.items():
        clean = clean_manifest_rel_path(v)
        if not clean:
            continue
        try:
            sz = int(str(k).strip())
            sized.append((sz, clean))
        except ValueError:
            unsized.append(clean)
    sized.sort(key=lambda item: item[0], reverse=True)
    out: list[str] = []
    seen: set[str] = set()
    for _, p in sized:
        if p not in seen:
            seen.add(p)
            out.append(p)
    for p in unsized:
        if p not in seen:
            seen.add(p)
            out.append(p)
    return out


def resolve_extension_icon(user_data_dir: str, ext_id: str) -> tuple[int, str, bytes]:
    ext_root = os.path.join(user_data_dir, "Default", "Extensions", ext_id)
    if not os.path.isdir(ext_root):
        return 404, "", b""
    try:
        ver_dirs = [
            d
            for d in os.listdir(ext_root)
            if os.path.isfile(os.path.join(ext_root, d, "manifest.json"))
        ]
    except OSError:
        return 404, "", b""
    if not ver_dirs:
        return 404, "", b""

    ver_dirs.sort(key=version_sort_key)
    for ver in reversed(ver_dirs):
        ver_dir = os.path.join(ext_root, ver)
        ver_real = os.path.realpath(ver_dir)
        manifest_path = os.path.join(ver_dir, "manifest.json")
        try:
            with open(manifest_path, "r", encoding="utf-8-sig") as f:
                manifest = json.load(f)
        except Exception:
            continue
        if not isinstance(manifest, dict):
            continue

        candidates: list[str] = []
        candidates.extend(_collect_icon_dict_paths(manifest.get("icons")))
        for act_key in ("action", "browser_action"):
            act_obj = manifest.get(act_key)
            if isinstance(act_obj, dict):
                candidates.extend(_collect_icon_dict_paths(act_obj.get("default_icon")))

        seen_paths: set[str] = set()
        for rel_path in candidates:
            if rel_path in seen_paths:
                continue
            seen_paths.add(rel_path)
            joined = os.path.join(ver_dir, *rel_path.split("/"))
            cand_real = os.path.realpath(joined)
            try:
                if os.path.commonpath([ver_real, cand_real]) != ver_real or cand_real == ver_real:
                    continue
            except ValueError:
                continue
            if not os.path.isfile(cand_real):
                continue
            try:
                st = os.stat(cand_real)
                if st.st_size <= 0 or st.st_size > MAX_EXTENSION_ICON_BYTES:
                    continue
                with open(cand_real, "rb") as img_f:
                    raw_bytes = img_f.read(MAX_EXTENSION_ICON_BYTES + 1)
            except OSError:
                continue
            if not raw_bytes or len(raw_bytes) > MAX_EXTENSION_ICON_BYTES:
                continue
            ctype = _detect_safe_extension_icon_mime(raw_bytes)
            if ctype:
                return 200, ctype, raw_bytes

    return 404, "", b""


def load_forcelist_extension_ids(policy_file: str) -> list[str]:
    if not policy_file or not os.path.isfile(policy_file):
        return []
    try:
        with open(policy_file, "r", encoding="utf-8") as f:
            data = json.load(f)
    except Exception:
        return []
    if not isinstance(data, dict):
        return []
    raw_list = data.get("ExtensionInstallForcelist")
    if not isinstance(raw_list, list):
        return []
    out: list[str] = []
    seen: set[str] = set()
    for entry in raw_list:
        if not isinstance(entry, str):
            continue
        ext_id = entry.split(";", 1)[0].strip().lower()
        if EXT_ID_RE.fullmatch(ext_id) and ext_id not in seen:
            seen.add(ext_id)
            out.append(ext_id)
    return out


def extension_storage_relpaths(ext_id: str) -> list[str]:
    return [
        os.path.join("Local Extension Settings", ext_id),
        os.path.join("Sync Extension Settings", ext_id),
        os.path.join("IndexedDB", f"chrome-extension_{ext_id}_0.indexeddb.leveldb"),
        os.path.join("IndexedDB", f"chrome-extension_{ext_id}_0.indexeddb.blob"),
    ]


def copy_dir_skip_locks(src_dir: str, dst_dir: str) -> None:
    for root, dirs, files in os.walk(src_dir, followlinks=False):
        rel = os.path.relpath(root, src_dir)
        target_root = dst_dir if rel == "." else os.path.join(dst_dir, rel)
        os.makedirs(target_root, mode=0o755, exist_ok=True)
        try:
            os.chmod(target_root, 0o755)
        except OSError:
            pass
        dirs[:] = [d for d in dirs if not os.path.islink(os.path.join(root, d))]
        for fname in files:
            if fname == "LOCK":
                continue
            src_file = os.path.join(root, fname)
            if os.path.islink(src_file) or not os.path.isfile(src_file):
                continue
            dst_file = os.path.join(target_root, fname)
            shutil.copy2(src_file, dst_file)
            try:
                os.chmod(dst_file, 0o644)
            except OSError:
                pass


def compute_extension_storage_mtime_ns(profile_default: str, ext_id: str) -> int:
    latest = 0
    for rel in extension_storage_relpaths(ext_id):
        base = os.path.join(profile_default, rel)
        if not os.path.isdir(base) or os.path.islink(base):
            continue
        try:
            st_base = os.stat(base)
            if st_base.st_mtime_ns > latest:
                latest = st_base.st_mtime_ns
        except OSError:
            continue
        for root, dirs, files in os.walk(base, followlinks=False):
            dirs[:] = [d for d in dirs if not os.path.islink(os.path.join(root, d))]
            for fname in files:
                if fname == "LOCK":
                    continue
                fpath = os.path.join(root, fname)
                if os.path.islink(fpath):
                    continue
                try:
                    st = os.stat(fpath)
                    if st.st_mtime_ns > latest:
                        latest = st.st_mtime_ns
                except OSError:
                    continue
    return latest


def snapshot_extension_templates(
    user_data_dir: str,
    templates_dir: str,
    policy_file: str,
    role: str,
    requested_ids: list[str] | None,
    snap_lock: threading.Lock,
) -> dict:
    if role != "source" or not templates_dir or not os.path.isdir(templates_dir) or not os.access(templates_dir, os.W_OK):
        return {"ok": True, "skipped": True}

    allowed_ids = load_forcelist_extension_ids(policy_file)
    has_policy = bool(policy_file and os.path.isfile(policy_file))
    allowed_set = set(allowed_ids)

    if not requested_ids:
        target_ids = allowed_ids
    else:
        target_ids = []
        seen: set[str] = set()
        for raw_id in requested_ids:
            cid = str(raw_id or "").strip().lower()
            if not EXT_ID_RE.fullmatch(cid) or cid in seen:
                continue
            if has_policy and cid not in allowed_set:
                continue
            seen.add(cid)
            target_ids.append(cid)

    if not target_ids:
        return {"ok": True, "skipped": False, "snapshotted": []}

    profile_default = os.path.join(user_data_dir, "Default")
    snapshotted: list[str] = []

    with snap_lock:
        for ext_id in target_ids:
            present_rels = []
            for rel in extension_storage_relpaths(ext_id):
                src_sub = os.path.join(profile_default, rel)
                if os.path.isdir(src_sub) and not os.path.islink(src_sub):
                    present_rels.append(rel)
            if not present_rels:
                continue

            rand_tag = secrets.token_hex(6)
            tmp_dir = os.path.join(templates_dir, f".{ext_id}.tmp-{rand_tag}")
            old_dir = os.path.join(templates_dir, f".{ext_id}.old-{rand_tag}")
            final_dir = os.path.join(templates_dir, ext_id)

            try:
                os.makedirs(tmp_dir, mode=0o755, exist_ok=True)
                try:
                    os.chmod(tmp_dir, 0o755)
                except OSError:
                    pass
                for rel in present_rels:
                    copy_dir_skip_locks(
                        os.path.join(profile_default, rel),
                        os.path.join(tmp_dir, rel),
                    )
                meta_path = os.path.join(tmp_dir, "meta.json")
                with open(meta_path, "w", encoding="utf-8") as mf:
                    json.dump(
                        {"id": ext_id, "updatedAt": int(time.time())},
                        mf,
                        separators=(",", ":"),
                    )
                try:
                    os.chmod(meta_path, 0o644)
                except OSError:
                    pass

                moved_old = False
                if os.path.lexists(final_dir):
                    os.replace(final_dir, old_dir)
                    moved_old = True
                try:
                    os.replace(tmp_dir, final_dir)
                except Exception:
                    if moved_old and os.path.lexists(old_dir) and not os.path.lexists(final_dir):
                        try:
                            os.replace(old_dir, final_dir)
                        except OSError:
                            pass
                    raise
                if moved_old:
                    shutil.rmtree(old_dir, ignore_errors=True)
                snapshotted.append(ext_id)
            except Exception:
                pass
            finally:
                if os.path.lexists(tmp_dir):
                    shutil.rmtree(tmp_dir, ignore_errors=True)
                if os.path.lexists(old_dir):
                    shutil.rmtree(old_dir, ignore_errors=True)

    return {"ok": True, "skipped": False, "snapshotted": snapshotted}


def run_extension_snapshot_watcher(
    stop_event: threading.Event,
    user_data_dir: str,
    templates_dir: str,
    policy_file: str,
    role: str,
    snap_lock: threading.Lock,
    poll_sec: float = 10.0,
    debounce_sec: float = 3.0,
) -> None:
    if role != "source":
        return
    profile_default = os.path.join(user_data_dir, "Default")
    last_snapshotted_ns: dict[str, int] = {}

    while not stop_event.is_set():
        if stop_event.wait(max(0.05, poll_sec)):
            break
        if not templates_dir or not os.path.isdir(templates_dir) or not os.access(templates_dir, os.W_OK):
            continue
        enabled_ids = load_forcelist_extension_ids(policy_file)
        if not enabled_ids:
            continue

        dirty_ids: list[str] = []
        observed_ns: dict[str, int] = {}
        for ext_id in enabled_ids:
            if ext_id not in last_snapshotted_ns:
                meta_path = os.path.join(templates_dir, ext_id, "meta.json")
                base_ns = 0
                if os.path.isfile(meta_path):
                    try:
                        base_ns = os.stat(meta_path).st_mtime_ns
                    except OSError:
                        base_ns = 0
                last_snapshotted_ns[ext_id] = base_ns

            cur_ns = compute_extension_storage_mtime_ns(profile_default, ext_id)
            if cur_ns > 0 and cur_ns > last_snapshotted_ns.get(ext_id, 0):
                dirty_ids.append(ext_id)
                observed_ns[ext_id] = cur_ns

        if not dirty_ids:
            continue

        # Debounce before snapshotting so in-flight LevelDB batch writes settle cleanly.
        for _ in range(2):
            if stop_event.wait(max(0.02, debounce_sec)):
                return
            settled = True
            for ext_id in dirty_ids:
                now_ns = compute_extension_storage_mtime_ns(profile_default, ext_id)
                if now_ns != observed_ns.get(ext_id, 0):
                    observed_ns[ext_id] = now_ns
                    settled = False
            if settled:
                break

        res = snapshot_extension_templates(
            user_data_dir,
            templates_dir,
            policy_file,
            role,
            dirty_ids,
            snap_lock,
        )
        for ext_id in res.get("snapshotted", []):
            now_ns = compute_extension_storage_mtime_ns(profile_default, ext_id)
            meta_path = os.path.join(templates_dir, ext_id, "meta.json")
            meta_ns = 0
            if os.path.isfile(meta_path):
                try:
                    meta_ns = os.stat(meta_path).st_mtime_ns
                except OSError:
                    meta_ns = 0
            last_snapshotted_ns[ext_id] = max(now_ns, meta_ns)


def probe_running_chrome_proc() -> tuple[str, dict[str, str]]:
    exe_path = ""
    env_vars: dict[str, str] = {}
    if not os.path.isdir("/proc"):
        return exe_path, env_vars
    wanted_keys = {
        "HOME",
        "WAYLAND_DISPLAY",
        "XDG_RUNTIME_DIR",
        "XDG_SESSION_TYPE",
        "DISPLAY",
        "DBUS_SESSION_BUS_ADDRESS",
        "LANGUAGE",
        "LANG",
    }
    try:
        for entry in os.listdir("/proc"):
            if not entry.isdigit():
                continue
            proc_dir = os.path.join("/proc", entry)
            try:
                with open(os.path.join(proc_dir, "cmdline"), "rb") as f:
                    cmd_raw = f.read(16384)
            except OSError:
                continue
            if b"--remote-debugging-port=9222" not in cmd_raw or b"--type=" in cmd_raw:
                continue
            try:
                resolved_exe = os.readlink(os.path.join(proc_dir, "exe"))
                if resolved_exe and os.path.isfile(resolved_exe) and os.access(resolved_exe, os.X_OK):
                    exe_path = resolved_exe
            except OSError:
                pass
            try:
                with open(os.path.join(proc_dir, "environ"), "rb") as f:
                    env_raw = f.read(65536)
                for kv in env_raw.split(b"\x00"):
                    if b"=" not in kv:
                        continue
                    k_b, v_b = kv.split(b"=", 1)
                    k = k_b.decode("utf-8", "ignore")
                    if k in wanted_keys:
                        v = v_b.decode("utf-8", "ignore").strip()
                        if v:
                            env_vars[k] = v
            except OSError:
                pass
            break
    except OSError:
        pass
    return exe_path, env_vars


def resolve_chrome_binary(proc_exe: str) -> str:
    override = os.environ.get("ANGE_APP_LAUNCHER_CHROME_BIN", "").strip()
    if override:
        if "/" in override:
            return override if (os.path.isfile(override) and os.access(override, os.X_OK)) else ""
        return shutil.which(override) or ""

    candidates = [
        "/opt/google/chrome/chrome",
        proc_exe,
        "/usr/bin/google-chrome-stable",
        "/usr/bin/google-chrome",
        "/usr/lib/chromium/chromium",
        "/usr/bin/chromium",
        "/usr/bin/chromium-browser",
    ]
    for c in candidates:
        if c and os.path.isfile(c) and os.access(c, os.X_OK):
            return c
    for name in ("google-chrome", "chromium", "chromium-browser"):
        found = shutil.which(name)
        if found:
            return found
    return ""


def build_chrome_desktop_env(proc_env: dict[str, str]) -> dict[str, str]:
    env = os.environ.copy()
    env.pop("APP_LAUNCHER_TOKEN", None)
    defaults = {
        "HOME": "/config",
        "WAYLAND_DISPLAY": "wayland-0",
        "XDG_RUNTIME_DIR": "/config/.XDG",
        "DISPLAY": ":0",
        "DBUS_SESSION_BUS_ADDRESS": "unix:path=/config/.XDG/bus",
    }
    for k, v in defaults.items():
        if not env.get(k):
            env[k] = v
    for k, v in proc_env.items():
        if v:
            env[k] = v
    return env


def is_cdp_ready(cdp_list_url: str) -> bool:
    try:
        req = urllib.request.Request(cdp_list_url, headers={"Host": "127.0.0.1:9222"})
        with urllib.request.urlopen(req, timeout=1.0) as resp:
            status = getattr(resp, "status", None)
            if status is None and hasattr(resp, "getcode"):
                status = resp.getcode()
            if status is not None and int(status) != 200:
                return False
            raw = resp.read(524288)
        items = json.loads(raw.decode("utf-8", "replace"))
        return isinstance(items, list)
    except Exception:
        return False


def poll_cdp_target(cdp_list_url: str, nonce: str, timeout_sec: float) -> dict | None:
    deadline = time.monotonic() + max(0.2, timeout_sec)
    while time.monotonic() < deadline:
        try:
            req = urllib.request.Request(cdp_list_url, headers={"Host": "127.0.0.1:9222"})
            with urllib.request.urlopen(req, timeout=1.0) as resp:
                raw = resp.read(524288)
            items = json.loads(raw.decode("utf-8", "replace"))
            if isinstance(items, list):
                for item in items:
                    if not isinstance(item, dict) or item.get("type") != "page":
                        continue
                    tab_id = str(item.get("id", "")).strip()
                    tab_url = str(item.get("url", "")).strip()
                    if not tab_id or not tab_url:
                        continue
                    q = urllib.parse.parse_qs(urllib.parse.urlsplit(tab_url).query)
                    if q.get("n") == [nonce]:
                        return {
                            "tabId": tab_id,
                            "url": tab_url,
                            "title": str(item.get("title", "")),
                        }
        except Exception:
            pass
        time.sleep(0.04)
    return None


class LauncherHTTPServer(socketserver.ThreadingMixIn, http.server.HTTPServer):
    daemon_threads = True
    allow_reuse_address = True


def make_handler(
    listen_port: int,
    expected_token: str,
    ext_template_role: str = "",
    snap_lock: threading.Lock | None = None,
):
    token_bytes = expected_token.encode("utf-8")
    effective_lock = snap_lock if snap_lock is not None else threading.Lock()
    cdp_list_url = (
        os.environ.get("ANGE_APP_LAUNCHER_CDP_LIST_URL", "").strip()
        or "http://127.0.0.1:9222/json/list"
    )
    user_data_dir = (
        os.environ.get("ANGE_APP_LAUNCHER_USER_DATA_DIR", "").strip()
        or "/config/chrome-profile"
    )
    templates_dir = (
        os.environ.get("ANGE_EXT_TEMPLATES_DIR", "").strip()
        or "/ange-ext-templates"
    )
    policy_file = (
        os.environ.get("ANGE_EXT_POLICY_FILE", "").strip()
        or "/etc/opt/chrome/policies/managed/ange-chrome.json"
    )
    effective_role = (
        os.environ.get("ANGE_EXT_TEMPLATE_ROLE", "").strip()
        or ext_template_role.strip()
    )
    try:
        poll_timeout = float(os.environ.get("ANGE_APP_LAUNCHER_TIMEOUT_SEC", "").strip() or "6.0")
    except ValueError:
        poll_timeout = 6.0

    class Handler(http.server.BaseHTTPRequestHandler):
        def log_message(self, format, *args):
            return

        def _send_bytes(self, status: int, content_type: str, body: bytes) -> None:
            try:
                self.send_response(status)
                self.send_header("Content-Type", content_type)
                self.send_header("Content-Length", str(len(body)))
                self.send_header("Cache-Control", "no-store")
                self.end_headers()
                self.wfile.write(body)
            except OSError:
                pass

        def _send_json(self, status: int, payload: dict) -> None:
            raw = json.dumps(payload, separators=(",", ":")).encode("utf-8")
            self._send_bytes(status, "application/json; charset=utf-8", raw)

        def _verify_token(self) -> bool:
            provided = (self.headers.get("X-AnGe-Launcher-Token") or "").strip()
            if not provided or not token_bytes:
                return False
            return hmac.compare_digest(provided.encode("utf-8"), token_bytes)

        def _read_json_dict(self, max_bytes: int = 4096) -> tuple[dict | None, str]:
            try:
                content_len = int(self.headers.get("Content-Length") or "0")
            except ValueError:
                return None, "invalid_content_length"
            if content_len < 0 or content_len > max_bytes:
                return None, "payload_too_large"
            body = self.rfile.read(content_len) if content_len > 0 else b"{}"
            try:
                data = json.loads(body.decode("utf-8")) if body.strip() else {}
            except Exception:
                return None, "invalid_json"
            if not isinstance(data, dict):
                return None, "invalid_json"
            return data, ""

        def do_GET(self) -> None:
            parsed = urllib.parse.urlsplit(self.path)
            if parsed.path == "/blank":
                client_ip = self.client_address[0] if self.client_address else ""
                if client_ip not in LOOPBACK_HOSTS:
                    self._send_json(403, {"error": "forbidden"})
                    return
                q = urllib.parse.parse_qs(parsed.query)
                theme = (q.get("theme", ["dark"])[0] or "dark").strip().lower()
                if theme == "light":
                    bg, scheme = "#ffffff", "light"
                else:
                    bg, scheme = "#0f1115", "dark"
                html = (
                    "<!doctype html><html><head><meta charset=\"utf-8\">"
                    f"<meta name=\"color-scheme\" content=\"{scheme}\">"
                    "<title>about:blank</title>"
                    f"<style>html,body{{margin:0;height:100%;background:{bg};overflow:hidden;}}</style>"
                    "</head><body></body></html>"
                ).encode("utf-8")
                self._send_bytes(200, "text/html; charset=utf-8", html)
                return

            if parsed.path == "/health":
                if not self._verify_token():
                    self._send_json(403, {"error": "forbidden"})
                    return
                self._send_json(200, {"ok": True})
                return

            if parsed.path == "/extension-options":
                if not self._verify_token():
                    self._send_json(403, {"error": "forbidden"})
                    return
                q = urllib.parse.parse_qs(parsed.query)
                ext_id = (q.get("id", [""])[0] or "").strip().lower()
                if not EXT_ID_RE.fullmatch(ext_id):
                    self._send_json(400, {"error": "invalid_extension_id"})
                    return
                self._send_json(200, resolve_extension_options(user_data_dir, ext_id))
                return

            if parsed.path == "/extension-icon":
                if not self._verify_token():
                    self._send_json(403, {"error": "forbidden"})
                    return
                q = urllib.parse.parse_qs(parsed.query)
                ext_id = (q.get("id", [""])[0] or "").strip().lower()
                if not EXT_ID_RE.fullmatch(ext_id):
                    self._send_json(400, {"error": "invalid_extension_id"})
                    return
                status, ctype, raw_icon = resolve_extension_icon(user_data_dir, ext_id)
                if status != 200 or not raw_icon or not ctype:
                    self._send_json(404, {"error": "extension_icon_not_found"})
                    return
                self._send_bytes(200, ctype, raw_icon)
                return

            self._send_json(404, {"error": "not_found"})

        def do_POST(self) -> None:
            parsed = urllib.parse.urlsplit(self.path)
            if parsed.path == "/snapshot-extension-templates":
                if not self._verify_token():
                    self._send_json(403, {"error": "forbidden"})
                    return
                data, err_code = self._read_json_dict(16384)
                if data is None:
                    self._send_json(400, {"error": err_code})
                    return
                raw_ids = data.get("ids")
                req_ids = None
                if raw_ids is not None:
                    if not isinstance(raw_ids, list):
                        self._send_json(400, {"error": "invalid_ids"})
                        return
                    req_ids = []
                    for item in raw_ids:
                        if not isinstance(item, str):
                            self._send_json(400, {"error": "invalid_extension_id"})
                            return
                        cid = item.strip().lower()
                        if not EXT_ID_RE.fullmatch(cid):
                            self._send_json(400, {"error": "invalid_extension_id"})
                            return
                        req_ids.append(cid)
                res = snapshot_extension_templates(
                    user_data_dir,
                    templates_dir,
                    policy_file,
                    effective_role,
                    req_ids,
                    effective_lock,
                )
                self._send_json(200, res)
                return

            if parsed.path == "/raise-window":
                if not self._verify_token():
                    self._send_json(403, {"error": "forbidden"})
                    return
                data, err_code = self._read_json_dict(4096)
                if data is None:
                    self._send_json(400, {"error": err_code})
                    return
                raw_match_token = data.get("matchToken", "")
                raw_title = data.get("title", "")
                if (raw_match_token is not None and not isinstance(raw_match_token, str)) or (
                    raw_title is not None and not isinstance(raw_title, str)
                ):
                    self._send_json(400, {"error": "invalid_params"})
                    return
                raw_timeout = data.get("timeoutMs", 180)
                if raw_timeout is None:
                    timeout_ms = 180
                else:
                    try:
                        timeout_ms = int(raw_timeout)
                    except (TypeError, ValueError):
                        timeout_ms = 180
                timeout_ms = max(20, min(1000, timeout_ms))
                res = wayland_raise_window(
                    match_token=raw_match_token or "",
                    title=raw_title or "",
                    timeout_ms=timeout_ms,
                )
                self._send_json(200, res)
                return

            if parsed.path != "/launch-app":
                self._send_json(404, {"error": "not_found"})
                return
            if not self._verify_token():
                self._send_json(403, {"error": "forbidden"})
                return

            data, err_code = self._read_json_dict(4096)
            if data is None:
                self._send_json(400, {"error": err_code})
                return

            raw_nonce = str(data.get("nonce", "") or "").strip()
            if not raw_nonce:
                nonce = secrets.token_hex(16)
            else:
                if not NONCE_RE.fullmatch(raw_nonce):
                    self._send_json(400, {"error": "invalid_nonce"})
                    return
                nonce = raw_nonce

            raw_theme = str(data.get("theme", "") or "").strip().lower()
            theme = "light" if raw_theme == "light" else "dark"

            proc_exe, proc_env = probe_running_chrome_proc()
            has_bin_override = bool(os.environ.get("ANGE_APP_LAUNCHER_CHROME_BIN", "").strip())
            if (not proc_exe and not has_bin_override) or not is_cdp_ready(cdp_list_url):
                self._send_json(503, {"error": "chrome_not_running"})
                return

            chrome_bin = resolve_chrome_binary(proc_exe)
            if not chrome_bin:
                self._send_json(500, {"error": "chrome_binary_not_found"})
                return

            blank_url = f"http://127.0.0.1:{listen_port}/blank?n={nonce}&theme={theme}"
            cmd = [
                chrome_bin,
                "--no-sandbox",
                "--test-type",
                "--password-store=basic",
                f"--user-data-dir={user_data_dir}",
                "--ozone-platform=wayland",
                "--start-maximized",
                f"--app={blank_url}",
            ]
            child_env = build_chrome_desktop_env(proc_env)

            try:
                proc = subprocess.Popen(
                    cmd,
                    stdin=subprocess.DEVNULL,
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                    env=child_env,
                    close_fds=True,
                )
                threading.Thread(target=proc.wait, daemon=True).start()
            except OSError as exc:
                self._send_json(500, {"error": "spawn_failed", "message": str(exc)})
                return

            matched = poll_cdp_target(cdp_list_url, nonce, poll_timeout)
            if matched is None:
                self._send_json(504, {"error": "launch_timeout"})
                return
            self._send_json(200, matched)

    return Handler


def main() -> int:
    lock_path = os.environ.get("ANGE_APP_LAUNCHER_LOCK_FILE", "").strip() or "/tmp/ange-app-launcher.lock"
    if not acquire_single_instance_lock(lock_path):
        return 0

    port, token = load_launcher_config()
    role = load_ext_template_role()
    if port < 1024 or port > 65535 or len(token) < 16:
        return 0

    user_data_dir = (
        os.environ.get("ANGE_APP_LAUNCHER_USER_DATA_DIR", "").strip()
        or "/config/chrome-profile"
    )
    templates_dir = (
        os.environ.get("ANGE_EXT_TEMPLATES_DIR", "").strip()
        or "/ange-ext-templates"
    )
    policy_file = (
        os.environ.get("ANGE_EXT_POLICY_FILE", "").strip()
        or "/etc/opt/chrome/policies/managed/ange-chrome.json"
    )
    try:
        poll_sec = float(os.environ.get("ANGE_EXT_SNAPSHOT_POLL_SEC", "").strip() or "10.0")
    except ValueError:
        poll_sec = 10.0
    try:
        debounce_sec = float(os.environ.get("ANGE_EXT_SNAPSHOT_DEBOUNCE_SEC", "").strip() or "3.0")
    except ValueError:
        debounce_sec = 3.0

    snap_lock = threading.Lock()
    stop_event = threading.Event()

    bind_host = os.environ.get("ANGE_APP_LAUNCHER_BIND", "").strip() or "0.0.0.0"
    handler_cls = make_handler(port, token, role, snap_lock)
    try:
        server = LauncherHTTPServer((bind_host, port), handler_cls)
    except OSError as exc:
        if exc.errno == errno.EADDRINUSE:
            return 0
        return 1

    if role == "source":
        threading.Thread(
            target=run_extension_snapshot_watcher,
            args=(
                stop_event,
                user_data_dir,
                templates_dir,
                policy_file,
                role,
                snap_lock,
                poll_sec,
                debounce_sec,
            ),
            daemon=True,
        ).start()

    shutdown_once = threading.Lock()
    did_shutdown = False

    def shutdown_with_final_snapshot() -> None:
        nonlocal did_shutdown
        with shutdown_once:
            if did_shutdown:
                return
            did_shutdown = True
        stop_event.set()
        if role == "source":
            try:
                snapshot_extension_templates(
                    user_data_dir,
                    templates_dir,
                    policy_file,
                    role,
                    None,
                    snap_lock,
                )
            except Exception:
                pass
        server.shutdown()

    def on_signal(_signum: int, _frame) -> None:
        threading.Thread(target=shutdown_with_final_snapshot, daemon=True).start()

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)

    try:
        server.serve_forever(poll_interval=0.2)
    finally:
        stop_event.set()
        server.server_close()
    return 0


if __name__ == "__main__":
    sys.exit(main())
# END_ANGE_APP_LAUNCHER_PY
PYAPPLAUNCHER
  chmod 0755 "$APP_LAUNCHER_SCRIPT"
  if command -v su >/dev/null 2>&1 && id -u abc >/dev/null 2>&1; then
    su -s /bin/sh abc -c 'nohup /usr/bin/python3 /tmp/ange-app-launcher.py >/dev/null 2>&1 </dev/null &' 2>/dev/null || true
  fi
fi

write_keepalive_autostart() {
  local target="$1"
  mkdir -p "$(dirname "$target")"
  cat > "$target" <<EOF
#!/bin/bash
# Managed by AnGe-Chrome 20-chrome-keepalive.sh
trap 'exit 0' TERM INT HUP
export LANGUAGE="${CHROME_UI_LANG}"
export ANGE_EXT_TEMPLATE_ROLE="${EXT_TEMPLATE_ROLE}"
gsettings set org.gnome.desktop.interface font-name "Sans ${BROWSER_UI_FONT_SIZE}" 2>/dev/null || true
if [ -n "${VALID_CDP_PROXY_PORT}" ] && [ -x "/usr/bin/python3" ] && [ -f "${CDP_PROXY_SCRIPT}" ]; then
  nohup /usr/bin/python3 "${CDP_PROXY_SCRIPT}" "${VALID_CDP_PROXY_PORT}" >/dev/null 2>&1 </dev/null &
fi
if [ -x "/usr/bin/python3" ] && [ -f "${AUDIO_ANCHOR_SCRIPT}" ]; then
  nohup /usr/bin/python3 "${AUDIO_ANCHOR_SCRIPT}" >/dev/null 2>&1 </dev/null &
fi
if [ -n "${VALID_APP_LAUNCHER_PORT}" ] && [ -x "/usr/bin/python3" ] && [ -f "${APP_LAUNCHER_SCRIPT}" ]; then
  nohup /usr/bin/python3 "${APP_LAUNCHER_SCRIPT}" >/dev/null 2>&1 </dev/null &
fi
while true; do
  if [ -n "${VALID_CDP_PROXY_PORT}" ] && [ -x "/usr/bin/python3" ] && [ -f "${CDP_PROXY_SCRIPT}" ]; then
    nohup /usr/bin/python3 "${CDP_PROXY_SCRIPT}" "${VALID_CDP_PROXY_PORT}" >/dev/null 2>&1 </dev/null &
  fi
  if [ -x "/usr/bin/python3" ] && [ -f "${AUDIO_ANCHOR_SCRIPT}" ]; then
    nohup /usr/bin/python3 "${AUDIO_ANCHOR_SCRIPT}" >/dev/null 2>&1 </dev/null &
  fi
  if [ -n "${VALID_APP_LAUNCHER_PORT}" ] && [ -x "/usr/bin/python3" ] && [ -f "${APP_LAUNCHER_SCRIPT}" ]; then
    nohup /usr/bin/python3 "${APP_LAUNCHER_SCRIPT}" >/dev/null 2>&1 </dev/null &
  fi
  rm -f \
    /config/chrome-profile/SingletonLock \
    /config/chrome-profile/SingletonSocket \
    /config/chrome-profile/SingletonCookie
  LANGUAGE="${CHROME_UI_LANG}" ${CHROME_WRAPPER} ${KIOSK_ARG} \${CHROME_CLI}
  sleep 1
done
EOF
  chmod +x "$target"
  chown abc:abc "$target" 2>/dev/null || true
}

# Idempotently generate Xcursor pixel-silhouette fingerprint table (/config/.ange-cursor-map.json)
# using pure Python 3 stdlib so the gateway can map standard Linux cursors to host-native CSS cursors.
if command -v python3 >/dev/null 2>&1; then
  mkdir -p /config 2>/dev/null || true
  python3 - <<'PYCURSOR' || true
# BEGIN_ANGE_XCURSOR_GEN_PY
import json
import os
import struct
import sys

OUT_PATH = os.environ.get("ANGE_CURSOR_OUT", "/config/.ange-cursor-map.json")
ALT_THEME_PATH = os.environ.get("ANGE_CURSOR_ALT", "/etc/alternatives/x-cursor-theme")
OVERRIDE_DIRS = os.environ.get("ANGE_CURSOR_DIRS", "").strip()

FNV_OFFSET = 0xcbf29ce484222325
FNV_PRIME = 0x100000001b3
MASK64 = 0xffffffffffffffff
XCURSOR_IMAGE_TYPE = 0xfffd0002
MAX_XCURSOR_FILE_BYTES = 8 * 1024 * 1024

# Exact priority order: default, pointer, text MUST come first so symlinks (e.g. Adwaita move -> default)
# never overwrite canonical arrow/hand/ibeam signatures when written via setdefault.
CURSOR_SPECS = [
    ("default", ["default", "left_ptr", "arrow", "top_left_arrow"]),
    ("pointer", ["pointer", "hand2", "hand1", "pointing_hand", "e29285e634086352946a0e7090d73106", "9d800788f1b08800ae810202380a0822"]),
    ("text", ["text", "xterm", "ibeam"]),
    ("grab", ["grab", "openhand"]),
    ("grabbing", ["grabbing", "closedhand", "dnd-none"]),
    ("move", ["move", "fleur", "size_all", "dnd-move", "4498f0e0c1937ffe01fd06f973665830", "9081237383d90e509aa00f00170e968f"]),
    ("not-allowed", ["not-allowed", "crossed_circle", "pirate", "03b6e0fcb3499374a867c041f52298f0"]),
    ("ew-resize", ["ew-resize", "sb_h_double_arrow", "size_hor", "h_double_arrow"]),
    ("ns-resize", ["ns-resize", "sb_v_double_arrow", "size_ver", "v_double_arrow"]),
    ("nesw-resize", ["nesw-resize", "size_bdiag", "fd_double_arrow"]),
    ("nwse-resize", ["nwse-resize", "size_fdiag", "bd_double_arrow"]),
    ("col-resize", ["col-resize", "split_h"]),
    ("row-resize", ["row-resize", "split_v"]),
    ("crosshair", ["crosshair", "tcross", "cross"]),
    ("wait", ["wait", "watch"]),
    ("progress", ["progress", "left_ptr_watch", "half-busy", "08e8e1c95fe2fc01f976f1e063a24ccd", "3ecb610c1bf2410f44200f48c40d3599"]),
    ("help", ["help", "question_arrow", "whats_this", "5c6cd98b3f3ebcb1f9c7f1c204630408", "d9ce0ab605698f320427677b458ad60b"]),
    ("zoom-in", ["zoom-in"]),
    ("zoom-out", ["zoom-out"]),
    ("all-scroll", ["all-scroll"]),
    ("copy", ["copy", "dnd-copy", "1081e37283d90000800003c07f3ef6bf", "6407b0e94181790501fd1e167b474872"]),
    ("alias", ["alias", "dnd-link", "link", "3085a0e285430894940527032f8b26df", "640fb0e74195791501fd1ed57b41487f"]),
    ("cell", ["cell", "plus"]),
    ("no-drop", ["no-drop", "dnd-no-drop", "forbidden"]),
    ("vertical-text", ["vertical-text"]),
    ("context-menu", ["context-menu"]),
    ("n-resize", ["n-resize", "top_side"]),
    ("s-resize", ["s-resize", "bottom_side"]),
    ("e-resize", ["e-resize", "right_side"]),
    ("w-resize", ["w-resize", "left_side"]),
    ("ne-resize", ["ne-resize", "top_right_corner"]),
    ("nw-resize", ["nw-resize", "top_left_corner"]),
    ("se-resize", ["se-resize", "bottom_right_corner"]),
    ("sw-resize", ["sw-resize", "bottom_left_corner"]),
]


def parse_inherits(theme_file: str) -> list[str]:
    out = []
    try:
        with open(theme_file, "r", encoding="utf-8", errors="ignore") as f:
            for line in f:
                s = line.strip()
                if not s or s.startswith("#") or "=" not in s:
                    continue
                k, v = s.split("=", 1)
                if k.strip().lower() == "inherits":
                    for item in v.replace(";", ",").split(","):
                        name = item.strip()
                        if name and name not in out:
                            out.append(name)
    except Exception:
        pass
    return out


def discover_cursor_dirs() -> list[str]:
    seen_real = set()
    dirs = []

    def add_dir(d: str) -> None:
        if not d or not os.path.isdir(d):
            return
        rp = os.path.realpath(d)
        if rp not in seen_real:
            seen_real.add(rp)
            dirs.append(d)

    if OVERRIDE_DIRS:
        for part in OVERRIDE_DIRS.split(":"):
            add_dir(part.strip())
        return dirs

    visited_themes = set()

    def scan_theme_name(name: str, depth: int = 0) -> None:
        if depth > 4 or not name or name in visited_themes:
            return
        visited_themes.add(name)
        base = os.path.join("/usr/share/icons", name)
        add_dir(os.path.join(base, "cursors"))
        idx = os.path.join(base, "index.theme")
        if os.path.isfile(idx):
            for inh in parse_inherits(idx):
                scan_theme_name(inh, depth + 1)

    if ALT_THEME_PATH and os.path.exists(ALT_THEME_PATH):
        real_alt = os.path.realpath(ALT_THEME_PATH)
        if os.path.isdir(real_alt):
            if os.path.basename(real_alt) == "cursors":
                add_dir(real_alt)
            else:
                add_dir(os.path.join(real_alt, "cursors"))
                idx = os.path.join(real_alt, "index.theme")
                if os.path.isfile(idx):
                    for inh in parse_inherits(idx):
                        scan_theme_name(inh, 1)
        elif os.path.isfile(real_alt):
            add_dir(os.path.join(os.path.dirname(real_alt), "cursors"))
            for inh in parse_inherits(real_alt):
                scan_theme_name(inh, 1)

    add_dir("/usr/share/icons/Adwaita/cursors")
    add_dir("/usr/share/icons/breeze_cursors/cursors")
    return dirs


def parse_xcursor_frames(fpath: str):
    try:
        st = os.stat(fpath)
        if st.st_size < 16 or st.st_size > MAX_XCURSOR_FILE_BYTES:
            return
        with open(fpath, "rb") as f:
            buf = f.read()
    except Exception:
        return

    if len(buf) < 16 or buf[:4] != b"Xcur":
        return
    hdr_size, _ver, ntoc = struct.unpack_from("<III", buf, 4)
    if hdr_size < 16 or ntoc == 0 or ntoc > 4096 or hdr_size + ntoc * 12 > len(buf):
        return

    mv = memoryview(buf)
    for i in range(ntoc):
        ctype, _subtype, pos = struct.unpack_from("<III", buf, hdr_size + i * 12)
        if ctype != XCURSOR_IMAGE_TYPE or pos + 36 > len(buf):
            continue
        chdr_size, c_type, _c_sub, _c_ver, w, h, _xhot, _yhot, _delay = struct.unpack_from("<IIIIIIIII", buf, pos)
        if c_type != XCURSOR_IMAGE_TYPE or chdr_size < 36 or w == 0 or h == 0 or w > 512 or h > 512:
            continue
        px_start = pos + chdr_size
        px_end = px_start + w * h * 4
        if px_end > len(buf):
            continue
        yield w, h, mv[px_start:px_end]


def compute_frame_signatures(w: int, h: int, raw) -> list[str]:
    # Xcursor pixels are little-endian ARGB32 -> byte layout [B, G, R, A].
    h_full = FNV_OFFSET
    codes = bytearray(w * h)
    min_x, min_y = w, h
    max_x, max_y = -1, -1
    off = 0
    for y in range(h):
        row_base = y * w
        for x in range(w):
            a = raw[off + 3]
            if a < 128:
                c = 0
            else:
                r = raw[off + 2]
                g = raw[off + 1]
                c = 2 if r > g + 30 else 1
                if x < min_x:
                    min_x = x
                if x > max_x:
                    max_x = x
                if y < min_y:
                    min_y = y
                if y > max_y:
                    max_y = y
            codes[row_base + x] = c
            h_full = ((h_full ^ c) * FNV_PRIME) & MASK64
            off += 4

    sigs = [f"{w}x{h}:{h_full:016x}"]
    if max_x >= min_x and max_y >= min_y:
        tw = max_x - min_x + 1
        th = max_y - min_y + 1
        h_trim = FNV_OFFSET
        for ty in range(min_y, max_y + 1):
            r_start = ty * w + min_x
            for c in codes[r_start : r_start + tw]:
                h_trim = ((h_trim ^ c) * FNV_PRIME) & MASK64
        sigs.append(f"t:{tw}x{th}:{h_trim:016x}")
    return sigs


def main() -> int:
    cursor_dirs = discover_cursor_dirs()
    if not cursor_dirs:
        return 0

    first_abs = os.path.abspath(cursor_dirs[0])
    theme_name = os.path.basename(os.path.dirname(first_abs)) or os.path.basename(first_abs)
    try:
        theme_mtime = max(int(os.stat(d).st_mtime) for d in cursor_dirs)
    except Exception:
        theme_mtime = 0

    if os.path.isfile(OUT_PATH):
        try:
            with open(OUT_PATH, "r", encoding="utf-8") as f:
                prev = json.load(f)
            if (
                isinstance(prev, dict)
                and prev.get("v") == 1
                and prev.get("theme") == theme_name
                and prev.get("mtime") == theme_mtime
                and isinstance(prev.get("map"), dict)
                and len(prev["map"]) > 0
            ):
                return 0
        except Exception:
            pass

    sig_map: dict[str, str] = {}
    for cdir in cursor_dirs:
        for css_name, aliases in CURSOR_SPECS:
            seen_files = set()
            for alias in aliases:
                candidate = os.path.join(cdir, alias)
                if not os.path.isfile(candidate):
                    continue
                real_f = os.path.realpath(candidate)
                if real_f in seen_files:
                    continue
                seen_files.add(real_f)
                for w, h, raw in parse_xcursor_frames(real_f):
                    for sig in compute_frame_signatures(w, h, raw):
                        sig_map.setdefault(sig, css_name)

    payload = {
        "v": 1,
        "theme": theme_name,
        "mtime": theme_mtime,
        "map": sig_map,
    }
    out_dir = os.path.dirname(os.path.abspath(OUT_PATH))
    if out_dir:
        os.makedirs(out_dir, exist_ok=True)
    tmp_path = f"{OUT_PATH}.tmp.{os.getpid()}"
    with open(tmp_path, "w", encoding="utf-8") as f:
        json.dump(payload, f, ensure_ascii=False, separators=(",", ":"))
    os.chmod(tmp_path, 0o644)
    os.replace(tmp_path, OUT_PATH)
    return 0


if __name__ == "__main__":
    sys.exit(main())
# END_ANGE_XCURSOR_GEN_PY
PYCURSOR
  chmod 644 /config/.ange-cursor-map.json 2>/dev/null || true
  chown abc:abc /config/.ange-cursor-map.json 2>/dev/null || true
fi

write_keepalive_autostart "/defaults/autostart"
write_keepalive_autostart "/config/.config/labwc/autostart"
if [ -d "/config/.config/openbox" ]; then
  write_keepalive_autostart "/config/.config/openbox/autostart"
fi
