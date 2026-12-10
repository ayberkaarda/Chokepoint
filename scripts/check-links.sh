#!/usr/bin/env bash
# Checks every relative link and image in the repository's Markdown files:
# the target file or directory exists and, for a link into a Markdown file
# (or within the same one), the #anchor names one of its headings, slugged
# the way GitHub does it. External links (http, https, mailto) are not
# fetched. Links inside fenced code blocks are ignored.
#
#   scripts/check-links.sh            check, failing on any broken link
#
# Env: PENDING, space-separated paths of assets another change will add
# (reported, not failed); default: the dashboard recording and screenshots.
# Needs python3.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
PY="$(command -v python3 2>/dev/null || true)"
{ [ -n "$PY" ] && "$PY" -c 1 2>/dev/null; } || PY="$(command -v python)"
PENDING="${PENDING-docs/images/demo.gif docs/images/screens/01-traffic-wall.png docs/images/screens/02-route-detail.png docs/images/screens/03-rule-editor.png docs/images/screens/04-capture-explorer.png docs/images/screens/05-replay-diff.png docs/images/screens/06-load-run.png}"

"$PY" - "$ROOT" "$PENDING" <<'PY'
import os, re, sys, unicodedata
from urllib.parse import unquote

root, pending = sys.argv[1], set(sys.argv[2].split())
skip_dirs = {".git", "node_modules", ".next", ".worktrees", ".orchestra", ".claude", "test-results", "playwright-report"}

def md_files():
    for d, dirs, files in os.walk(root):
        dirs[:] = [x for x in dirs if x not in skip_dirs]
        for f in files:
            if f.lower().endswith(".md"):
                yield os.path.join(d, f)

def strip_code(text):
    out, fence = [], None
    for line in text.splitlines():
        m = re.match(r"^\s*(```+|~~~+)", line)
        if m:
            if fence is None:
                fence = m.group(1)[:3]
            elif line.strip().startswith(fence):
                fence = None
            out.append("")
            continue
        out.append("" if fence else re.sub(r"`[^`]*`", "", line))
    return out

def slug(heading):
    h = re.sub(r"<[^>]+>", "", heading).strip().lower()
    h = h.replace("`", "")
    h = "".join(c for c in h if c in " -_" or unicodedata.category(c)[0] in "LN")
    return h.replace(" ", "-")

anchor_cache = {}
def anchors(path):
    if path not in anchor_cache:
        seen, out = {}, set()
        fence = None
        for line in open(path, encoding="utf-8").read().splitlines():
            m = re.match(r"^\s*(```+|~~~+)", line)
            if m:
                fence = None if fence else m.group(1)[:3]
                continue
            if fence:
                continue
            m = re.match(r"^(#{1,6})\s+(.*?)\s*#*\s*$", line)
            if m:
                s = slug(m.group(2))
                n = seen.get(s, 0)
                seen[s] = n + 1
                out.add(s if n == 0 else f"{s}-{n}")
        anchor_cache[path] = out
    return anchor_cache[path]

link_re = re.compile(r"!?\[(?:[^\[\]]|\[[^\]]*\])*\]\(\s*<?([^)\s>]+)>?(?:\s+\"[^\"]*\")?\s*\)")
src_re = re.compile(r"""<(?:img|a|source)\b[^>]*?\b(?:src|href)\s*=\s*["']([^"']+)["']""", re.I)

broken, waiting, checked = [], set(), 0
for f in sorted(md_files()):
    rel_f = os.path.relpath(f, root).replace(os.sep, "/")
    lines = strip_code(open(f, encoding="utf-8").read())
    for no, line in enumerate(lines, 1):
        for target in link_re.findall(line) + src_re.findall(line):
            if re.match(r"^[a-z][a-z0-9+.-]*:", target, re.I):
                continue  # http:, https:, mailto:
            checked += 1
            path, _, frag = target.partition("#")
            path = unquote(path)
            dest = f if path == "" else os.path.normpath(os.path.join(os.path.dirname(f), path))
            rel_dest = os.path.relpath(dest, root).replace(os.sep, "/")
            if not os.path.exists(dest):
                if rel_dest in pending:
                    waiting.add(rel_dest)
                else:
                    broken.append(f"{rel_f}:{no}: missing {target}")
                continue
            if frag and dest.lower().endswith(".md") and os.path.isfile(dest):
                if unquote(frag).lower() not in anchors(dest):
                    broken.append(f"{rel_f}:{no}: no heading for #{frag} in {rel_dest}")

for w in sorted(waiting):
    print(f"pending (added by another change): {w}")
for b in broken:
    print(f"BROKEN {b}")
print(f"{checked} relative links checked, {len(broken)} broken, {len(waiting)} pending")
sys.exit(1 if broken else 0)
PY
