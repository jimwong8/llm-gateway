#!/usr/bin/env bash
# =============================================================================
# LLM Gateway — build + deploy + verify with an entrypoint guard.
#
# PURPOSE
#   A build made from the wrong Go entrypoint produces a byte-plausible binary
#   that passes every size/md5 check and then fails SILENTLY at runtime:
#   the legacy entry registers no channels, so routing resolves channel=""
#   and falls through to the mock fallback provider (whose providerName comes
#   from DEFAULT_PROVIDER, so the stub text misleadingly says "provider=anthropic").
#   Every model — including AUTO and council — then returns a stub while HTTP
#   status, /health and mock_mode=false all still look healthy.
#
#   This script refuses to deploy such an artifact, and verifies behaviour
#   (not just strings) after the swap.
#
# USAGE
#   ./deploy-safe.sh                 # build + deploy + verify
#   ./deploy-safe.sh --build-only    # build + gate the artifact, deploy nothing
#
# DEPENDS ON
#   /usr/local/sbin/llm-gateway-deploy  — the canonical rolling swap (atomic mv,
#   per-step health gate, trap-based rollback on abort). This script does NOT
#   hand-roll stop/cp/start: an interrupted hand-rolled deploy is exactly how
#   production went down previously. If that tool is missing, this script stops
#   rather than improvising a stop-all -> cp -> start-all sequence.
# =============================================================================
set -euo pipefail

PROJ=/home/jimwong/projects/llm-gateway
BIN="$PROJ/llm-gateway"
BUILD_OUT="${TMPDIR:-/home/jimwong}/llm-gateway.build.$$"
ENTRY=./cmd/server          # the ONLY allowed entrypoint
DEPLOYER=/usr/local/sbin/llm-gateway-deploy
GATEWAY=http://10.100.1.17:8085

red()   { printf '\033[31m%s\033[0m\n' "$*"; }
green() { printf '\033[32m%s\033[0m\n' "$*"; }
truncate_str(){ local s="$1"; printf '%s' "${s//$"\n"/ }"; }
yellow(){ printf '\033[33m%s\033[0m\n' "$*"; }
info()  { printf '\033[36m=> %s\033[0m\n' "$*"; }

cd "$PROJ"

# --- 0. mutual exclusion -----------------------------------------------------
# Two agent sessions worked this gateway concurrently on 2026-11-22: the binary
# was swapped four times in 40 minutes, .env was rewritten underneath the other
# session, and the rolling restarts killed an in-flight council run (a run of
# 502s that looked like a council defect but was somebody else's restart).
# A deploy is machine-global, so serialise it: a second deploy must fail fast
# rather than interleave.
DEPLOY_LOCK=/tmp/llm-gateway-deploy.lock
exec 9>"$DEPLOY_LOCK"
if ! flock -n 9; then
    red "another deploy holds $DEPLOY_LOCK — refusing to run concurrently."
    red "wait for it to finish, or check 'fuser $DEPLOY_LOCK'."
    exit 1
fi

# .env is read by the units at start. Snapshot it: if another session rewrites
# it while we build, the binary we are about to ship was never tested against
# the config it will run with.
ENV_SUM_BEFORE=$(md5sum "$PROJ/.env" 2>/dev/null | cut -d' ' -f1)
info "config snapshot: .env md5 ${ENV_SUM_BEFORE:0:12}"

# --- 0.5 test gate -----------------------------------------------------------
# The tree must be green before its bytes reach production. Tests were once
# allowed to rot: two test files stopped compiling for months and nothing
# noticed, because no step in the deploy path ever ran them.
# SKIP_TEST_GATE=1 is the documented escape hatch for a hotfix; anything else
# that fails this gate never gets near the rolling swap.
# No trap here on purpose: line ~125 installs `trap release_lease EXIT`, and a
# second EXIT trap would silently drop the lease release.
VET_LOG="$PROJ/.deploy-vet.$$"
TEST_LOG="$PROJ/.deploy-test.$$"
if [[ "${SKIP_TEST_GATE:-0}" != "1" ]]; then
    info "test gate: go vet ./... && go test ./... -count=1"
    if ! go vet ./... >"$VET_LOG" 2>&1; then
        red "go vet failed - refusing to deploy:"
        while IFS= read -r line; do red "    $line"; done < <(head -20 "$VET_LOG")
        rm -f "$VET_LOG" "$TEST_LOG"
        exit 1
    fi
    if ! go test ./... -count=1 >"$TEST_LOG" 2>&1; then
        red "go test failed - refusing to deploy (SKIP_TEST_GATE=1 to override):"
        while IFS= read -r line; do red "    $line"; done < <(grep -E '^(FAIL|---)' "$TEST_LOG" | head -20)
        rm -f "$VET_LOG" "$TEST_LOG"
        exit 1
    fi
    rm -f "$VET_LOG" "$TEST_LOG"
    green "test gate passed (go vet + go test)"
else
    yellow "test gate skipped (SKIP_TEST_GATE=1)"
fi

# --- 1. build ---------------------------------------------------------------
info "building $ENTRY"
rm -f "$BUILD_OUT"
go build -buildvcs=false -o "$BUILD_OUT" "$ENTRY"
[[ -x "$BUILD_OUT" ]] || { red "build failed"; exit 1; }

# --- 2. gate the artifact on its feature strings ----------------------------
# NEVER write `strings "$f" | grep -qF s` under `set -o pipefail`: grep -q exits
# on first match, strings dies with SIGPIPE (141), the pipeline reports failure,
# and a GOOD binary is reported as missing the very string being checked.
# Capture first, then match.
info "gating artifact on channel-registration feature strings..."
STRINGS_OUT=$(strings "$BUILD_OUT" 2>/dev/null || true)
MISSING=()
for s in "registered active channels" \
         "refreshed active channels" \
         "default model has no registered execution channel" \
         "channel reconcile loop started"; do
    grep -qF -- "$s" <<<"$STRINGS_OUT" || MISSING+=("$s")
done
if (( ${#MISSING[@]} > 0 )); then
    red "REFUSING TO DEPLOY — artifact is missing:"
    for m in "${MISSING[@]}"; do red "    - $m"; done
    red "  These strings are emitted by the production entry (cmd/server/main.go)."
    red "  A build from the legacy entry registers no channels and serves stubs."
    red "  Check that the build used '$ENTRY' and not './cmd'."
    rm -f "$BUILD_OUT"
    exit 1
fi
green "artifact gate passed (channel registration present)"

if [[ "${1:-}" == "--build-only" ]]; then
    green "built + gated: $BUILD_OUT"
    exit 0
fi

# --- 2b. 认领整机变更权 ------------------------------------------------------
# flock 只挡"两个部署同时跑"；这里挡的是"A 在改 .env / 手动重启时 B 部署"。
# 2026-11-22 的实际事故就是这样：两个会话并行，二进制 40 分钟换了 4 次手。
# 租约工具的权威副本在仓库里（可溯源、可恢复），/usr/local/sbin 是安装副本。
# 不做"找不到就跳过"的写法 —— 那会让整套防护静默消失。
LEASE="$PROJ/scripts/gw-lease.py"
[[ -f "$LEASE" ]] || LEASE=/usr/local/sbin/gw-lease
run_lease(){ python3 "$LEASE" "$@"; }
LEASE_WATCH=""
if ! run_lease acquire --ttl 3600 \
        --purpose "deploy $(hostname -s) $(date '+%F %H:%M')"; then
    red "未取得网关变更租约 —— 有别的会话正在改这台机器，停手。"
    rm -f "$BUILD_OUT"
    exit 3
fi
# 构建+滚动替换可能很久，持续续租，避免自己把自己锁在门外
( while :; do sleep 120; run_lease extend --ttl 3600 >/dev/null 2>&1 || break; done ) &
LEASE_WATCH=$!
release_lease(){
    [[ -n "${LEASE_WATCH:-}" ]] && kill "$LEASE_WATCH" 2>/dev/null
    run_lease release >/dev/null 2>&1
    return 0
}
trap release_lease EXIT

# --- 3. deploy via the canonical rolling swap --------------------------------
if [[ ! -x "$DEPLOYER" ]]; then
    red "canonical deployer $DEPLOYER is missing."
    red "Do NOT hand-roll stop/cp/start — use $DEPLOYER, or restore it first."
    rm -f "$BUILD_OUT"
    exit 1
fi
ENV_SUM_AFTER=$(md5sum "$PROJ/.env" 2>/dev/null | cut -d' ' -f1)
if [[ "$ENV_SUM_BEFORE" != "$ENV_SUM_AFTER" ]]; then
    red "REFUSING TO DEPLOY — .env changed while building."
    red "  before: ${ENV_SUM_BEFORE:0:12}  after: ${ENV_SUM_AFTER:0:12}"
    red "  Another session is editing the config. Re-run once it is settled so"
    red "  the binary ships against the config it will actually run with."
    rm -f "$BUILD_OUT"
    exit 1
fi
info "deploying via $DEPLOYER"
sudo -n "$DEPLOYER" "$BUILD_OUT"
rm -f "$BUILD_OUT"

# --- 4. verify behaviour, not strings ---------------------------------------
API_KEY=$(grep -oP '(?<=^ADMIN_API_KEY=).*' "$PROJ/.env" 2>/dev/null | head -1)
[[ -n "$API_KEY" ]] || API_KEY=ok0115ok

info "verifying /v1/models catalogue size..."
N=$(curl -s -m 20 "$GATEWAY/v1/models" -H "Authorization: Bearer $API_KEY" \
      | python3 -c 'import sys,json;print(len(json.load(sys.stdin).get("data",[])))' 2>/dev/null || echo 0)
if (( N < 6 )); then
    red "only $N models listed (expected >= 6) — channels likely not registered."
    red "check: journalctl -u llm-gateway@1.service | grep 'resolved execution route'"
    red "         (a literal channel=\"\" means the stub-fallback failure mode)"
    exit 1
fi
green "/v1/models = $N"

info "verifying a real completion (must not be a mock stub)..."
# The verify model must be one that actually has an active channel with credit.
# Hardcoding a single model made this step report a FAILED deploy on a healthy
# binary: deepseek-v4-flash had 0 active channels, the request fell through to
# a provider with balance=0, and "credit insufficient balance" was printed as
# "unexpected completion shape" (2026-11-22).
# Defaults follow the live AUTO pool. beam-free and particle-1:free were
# removed upstream (410 ModelDeprecated / 404 free tier retired), so keeping
# them here only burned two failed attempts on every deploy.
VERIFY_MODELS="${DEPLOY_VERIFY_MODELS:-deepseek-v4.1-flash,minimaxai/minimax-m3.1-flash,sensenova-6.8-flash-lite}"
VERIFY_OK=0
LAST_RESP=""
for VM in ${VERIFY_MODELS//,/ }; do
    RESP=$(curl -s -m 60 "$GATEWAY/v1/chat/completions" \
            -H "Authorization: Bearer $API_KEY" -H 'Content-Type: application/json' \
            -d "{\"model\":\"$VM\",\"messages\":[{\"role\":\"user\",\"content\":\"reply OK\"}],\"max_tokens\":30}" 2>/dev/null || echo "")
    if grep -qF "mock response" <<<"$RESP"; then
        red "completion is still a mock stub — the deployed binary registered no channels."
        exit 1
    fi
    if grep -qF '"choices"' <<<"$RESP"; then
        green "real completion confirmed (model=$VM)"
        VERIFY_OK=1
        break
    fi
    # A single model's quota/credit problem says nothing about the deploy.
    LAST_RESP="$RESP"
    yellow "  $VM unavailable: $(truncate_str "${RESP:0:120}")"
done
if (( VERIFY_OK == 0 )); then
    red "no verify model produced a completion — channels may not be registered."
    red "last response: ${LAST_RESP:0:300}"
    red "override with DEPLOY_VERIFY_MODELS=<m1,m2>"
    exit 1
fi

info "registration log:"
journalctl -u llm-gateway@1.service --since "3 min ago" --no-pager 2>/dev/null \
    | grep -E "registered active channels" | tail -2 || true

green ""
green "deploy + verify complete"
