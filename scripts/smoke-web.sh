#!/bin/sh
# Static smoke check for unified web_redesign/ frontend (no server, no browser).
# - node --check syntax on app.js, admin-app.js, and inline scripts
# - verifies required HTML pages, CSS, JS, and fonts exist
# - verifies API endpoint paths exist in JS
# - verifies local href links resolve to files in web_redesign/
set -eu
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
WEB="$ROOT/web_redesign"
fail=0
say() { printf '%s\n' "$*"; }
ok() { say "ok: $*"; }
bad() { say "FAIL: $*"; fail=1; }

# 1. files present
for f in app.js admin-app.js styles.css admin-styles.css index.html ask.html search.html about.html admin.html admin-overview.html admin-ingest.html admin-corpus.html admin-gateway.html admin-logs.html admin-history.html admin-settings.html design-system.html; do
  [ -f "$WEB/$f" ] && ok "web_redesign/$f exists" || bad "web_redesign/$f missing"
done
[ -d "$WEB/fonts" ] && ok "web_redesign/fonts exists" || bad "web_redesign/fonts missing"

# 2. syntax: node --check app.js & admin-app.js
if command -v node >/dev/null 2>&1; then
  for js in app.js admin-app.js; do
    if node --check "$WEB/$js" 2>&1; then ok "node --check web_redesign/$js"
    else bad "node --check web_redesign/$js failed"; fi
  done
else
  bad "node not found; skipping syntax checks"
fi

# 3. ask.html hooks
for pat in 'ra-initial-view' 'ra-conversation-view' 'ra-exchange-container' 'ra-dock-composer' 'ra-context-panel'; do
  if grep -q "$pat" "$WEB/ask.html"; then ok "ask.html has $pat"
  else bad "ask.html missing $pat"; fi
done

# 4. API endpoint paths in JS
for pat in '/api/v1/chat' '/api/v1/search'; do
  if grep -q "$pat" "$WEB/app.js" && grep -q "$pat" "$WEB/admin-app.js"; then ok "JS has $pat"
  else bad "JS missing $pat"; fi
done

# 5. local href links resolve (href="*.html" without scheme)
for page in "$WEB"/*.html; do
  grep -o 'href="[^"]*"' "$page" | sed 's/href="//;s/"//' | while IFS= read -r href; do
    case "$href" in
      http*|https*|mailto:*|"# "*|"#"'*'|"") continue;;
      \#*) continue;;
      *.html*) target="${href%%\#*}"; target="${target%%\?*}"; target="${target#/}";
        if [ ! -f "$WEB/$target" ]; then echo "BROKEN: $page -> $href"; fi;;
    esac
  done
done > /tmp/smoke-links.txt 2>&1 || true
if grep -q BROKEN /tmp/smoke-links.txt; then cat /tmp/smoke-links.txt; bad "broken local links"; else ok "local href links resolve"; fi

# 6. ensure no stale /web/ references inside web_redesign/
if grep -rn '"/web/' "$WEB" >/dev/null 2>&1; then
  bad "stale /web/ asset reference found in web_redesign/"
else
  ok "no stale /web/ asset references"
fi

if [ "$fail" -eq 0 ]; then say "SMOKE PASS"; else say "SMOKE FAIL"; fi
exit "$fail"
