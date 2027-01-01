#!/usr/bin/env sh
# AnGe-Chrome 内置免费商用开源字体一键下载脚本
# 将 5 套免费商用开源字体（HarmonyOS Sans SC、MiSans、Noto Serif CJK SC、Inter、JetBrains Mono）
# 从官方发布源下载并解压至 deploy/data/fonts/builtin/（支持已存在跳过或 --force 强制重下）。
set -eu

SCRIPT_DIR="$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)"
DEPLOY_DIR="$(CDPATH= cd -- "$SCRIPT_DIR/.." && pwd)"
FONTS_ROOT="${ANGE_FONTS_DEST_DIR:-$DEPLOY_DIR/data/fonts}"
FORCE=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --force|-f)
      FORCE=1
      shift
      ;;
    --dir)
      if [ "$#" -lt 2 ]; then
        echo "错误: --dir 需要指定目标目录路径" >&2
        exit 1
      fi
      FONTS_ROOT="$2"
      shift 2
      ;;
    --help|-h)
      cat <<'EOF'
用法: ./deploy/scripts/download-fonts.sh [--force] [--dir <fonts_root>]

说明:
  下载 5 套免费商用开源字体到 <fonts_root>/builtin/（默认 deploy/data/fonts/builtin/）：
  1. HarmonyOS Sans SC (华为鸿蒙黑体，免费商用)
  2. MiSans            (小米澎湃黑体，免费商用)
  3. Noto Serif CJK SC (思源宋体简体，SIL OFL 1.1)
  4. Inter             (现代西文 UI 无衬线，SIL OFL 1.1)
  5. JetBrains Mono    (现代等宽字体，SIL OFL 1.1)
EOF
      exit 0
      ;;
    *)
      echo "未知参数: $1（使用 --help 查看帮助）" >&2
      exit 1
      ;;
  esac
done

BUILTIN_DIR="$FONTS_ROOT/builtin"
CUSTOM_DIR="$FONTS_ROOT/custom"
mkdir -p "$BUILTIN_DIR" "$CUSTOM_DIR"
chmod 0755 "$FONTS_ROOT" "$BUILTIN_DIR" "$CUSTOM_DIR" 2>/dev/null || true

# 清理旧版本残留的中间字重（对齐 Windows Light / Regular / Bold 三档标准，避免 Linux 下中文 400/500 异常加粗）
prune_retired_builtin_weights() {
  for stale in \
    HarmonyOS_Sans_SC_Medium.ttf \
    MiSans-ExtraLight.ttf \
    MiSans-Medium.ttf \
    MiSans-Semibold.ttf \
    NotoSerifSC-Medium.otf \
    NotoSerifSC-SemiBold.otf
  do
    if [ -f "$BUILTIN_DIR/$stale" ]; then
      rm -f "$BUILTIN_DIR/$stale"
      echo "[清理] 已移除旧内置中间字重 $BUILTIN_DIR/$stale"
    fi
  done
}

prune_retired_builtin_weights

TMP_DIR="$(mktemp -d "${TMPDIR:-/tmp}/ange-fonts.XXXXXX")"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

download_file() {
  url="$1"
  dest="$2"
  if command -v curl >/dev/null 2>&1; then
    curl -fL --retry 3 --connect-timeout 20 -o "$dest" "$url"
  elif command -v wget >/dev/null 2>&1; then
    wget -O "$dest" "$url"
  else
    echo "错误: 未找到 curl 或 wget，无法下载 $url" >&2
    exit 1
  fi
}

extract_matching_fonts() {
  zip_path="$1"
  out_dir="$2"
  pattern="$3"

  if command -v python3 >/dev/null 2>&1; then
    python3 - "$zip_path" "$out_dir" "$pattern" <<'PYEXTRACT'
import fnmatch
import os
import shutil
import sys
import zipfile

zip_path, out_dir, raw_patterns = sys.argv[1], sys.argv[2], sys.argv[3]
patterns = [p.strip() for p in raw_patterns.split("|") if p.strip()]
extracted = 0

with zipfile.ZipFile(zip_path, "r") as zf:
    for info in zf.infolist():
        if info.is_dir():
            continue
        base = os.path.basename(info.filename)
        if not base or base.startswith("."):
            continue
        if any(fnmatch.fnmatch(base, pat) for pat in patterns):
            dst = os.path.join(out_dir, base)
            tmp = dst + ".tmp"
            with zf.open(info, "r") as src, open(tmp, "wb") as out:
                shutil.copyfileobj(src, out)
            os.chmod(tmp, 0o644)
            os.replace(tmp, dst)
            extracted += 1

if extracted == 0:
    sys.stderr.write(f"未在压缩包 {zip_path} 中找到匹配 {raw_patterns} 的字体文件\n")
    sys.exit(1)
print(f"  -> 已提取 {extracted} 个字体文件")
PYEXTRACT
  elif command -v unzip >/dev/null 2>&1; then
    sub_tmp="$TMP_DIR/extract.$$"
    list_file="$TMP_DIR/matches.$$"
    rm -rf "$sub_tmp" "$list_file"
    mkdir -p "$sub_tmp"
    unzip -q -o "$zip_path" -d "$sub_tmp"
    found=0
    OLD_IFS="$IFS"
    IFS="|"
    for pat in $pattern; do
      IFS="$OLD_IFS"
      : > "$list_file"
      find "$sub_tmp" -type f -name "$pat" -print > "$list_file" 2>/dev/null || true
      while IFS= read -r f; do
        [ -n "$f" ] || continue
        base="$(basename "$f")"
        cp "$f" "$out_dir/$base.tmp"
        chmod 0644 "$out_dir/$base.tmp" 2>/dev/null || true
        mv "$out_dir/$base.tmp" "$out_dir/$base"
        found=$((found + 1))
      done < "$list_file"
    done
    IFS="$OLD_IFS"
    rm -rf "$sub_tmp" "$list_file"
    if [ "$found" -eq 0 ]; then
      echo "未在压缩包 $zip_path 中找到匹配 $pattern 的字体文件" >&2
      exit 1
    fi
    echo "  -> 已提取 $found 个字体文件"
  else
    echo "错误: 需要 python3 或 unzip 以解压字体包" >&2
    exit 1
  fi
}

install_font_pack() {
  label="$1"
  marker_glob="$2"
  url="$3"
  zip_name="$4"
  extract_pats="$5"

  if [ "$FORCE" -eq 0 ]; then
    set -- "$BUILTIN_DIR"/$marker_glob
    if [ -f "$1" ]; then
      echo "[跳过] $label 已存在 ($1)"
      return 0
    fi
  fi

  echo "[下载] $label <- $url"
  zip_file="$TMP_DIR/$zip_name"
  download_file "$url" "$zip_file"
  extract_matching_fonts "$zip_file" "$BUILTIN_DIR" "$extract_pats"
  rm -f "$zip_file"
}

install_font_pack \
  "HarmonyOS Sans SC" \
  "HarmonyOS_Sans_SC_Regular.ttf" \
  "https://developer.huawei.com/images/download/general/HarmonyOS-Sans.zip" \
  "HarmonyOS-Sans.zip" \
  "HarmonyOS_Sans_SC_Light.ttf|HarmonyOS_Sans_SC_Regular.ttf|HarmonyOS_Sans_SC_Bold.ttf"

install_font_pack \
  "MiSans" \
  "MiSans-Regular.ttf" \
  "https://hyperos.mi.com/font-download/MiSans.zip" \
  "MiSans.zip" \
  "MiSans-Light.ttf|MiSans-Regular.ttf|MiSans-Bold.ttf"

install_font_pack \
  "Noto Serif CJK SC" \
  "NotoSerifSC-Regular.otf" \
  "https://github.com/notofonts/noto-cjk/releases/download/Serif2.003/14_NotoSerifSC.zip" \
  "14_NotoSerifSC.zip" \
  "NotoSerifSC-Regular.otf|NotoSerifSC-Bold.otf"

install_font_pack \
  "Inter" \
  "InterVariable.ttf" \
  "https://github.com/rsms/inter/releases/download/v4.1/Inter-4.1.zip" \
  "Inter-4.1.zip" \
  "InterVariable.ttf|InterVariable-Italic.ttf"

install_font_pack \
  "JetBrains Mono" \
  "JetBrainsMono-Regular.ttf" \
  "https://github.com/JetBrains/JetBrainsMono/releases/download/v2.304/JetBrainsMono-2.304.zip" \
  "JetBrainsMono-2.304.zip" \
  "JetBrainsMono-Regular.ttf|JetBrainsMono-Bold.ttf"

echo "完成: 开源内置字体已就绪 -> $BUILTIN_DIR"
