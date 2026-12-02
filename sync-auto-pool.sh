#!/bin/bash
# 把 AUTO_POOL_WHITELIST 里的模型合并进 .env 的 DEFAULT_MODEL_POOL
# 用法: ./sync-auto-pool.sh [--dry-run]
# 幂等：可重复执行；白名单成员永不被移除
set -euo pipefail

ENV=/home/jimwong/projects/llm-gateway/.env
WL=/home/jimwong/projects/llm-gateway/AUTO_POOL_WHITELIST
DRY=0
[ "${1:-}" = "--dry-run" ] && DRY=1

[ -f "$ENV" ] || { echo "找不到 $ENV"; exit 1; }
[ -f "$WL" ]  || { echo "找不到 $WL"; exit 1; }

# 现有池
CUR=$(grep -E "^DEFAULT_MODEL_POOL=" "$ENV" | head -1 | cut -d= -f2-)
# 白名单（去注释/空行）
WLIST=$(grep -vE "^[[:space:]]*#|^[[:space:]]*$" "$WL" | sed "s/^[[:space:]]*//;s/[[:space:]]*$//")

# 合并去重（保持顺序：现有池在前，白名单新增在后）
MERGED=$(printf "%s\n%s\n" "$CUR" "$WLIST" | tr "," "\n" \
  | sed "s/^[[:space:]]*//;s/[[:space:]]*$//" \
  | awk "NF && !seen[\$0]++" | paste -sd, -)

echo "现有池: $CUR"
echo "白名单:  $(echo "$WLIST" | paste -sd, -)"
echo "合并后:  $MERGED"

if [ "$DRY" = "1" ]; then echo "[dry-run] 未写入"; exit 0; fi

# 备份
cp "$ENV" "$ENV.bak-poolsync-$(date +%Y%m%d-%H%M%S)"
# 写回（整行替换）
python3 - "$ENV" "$MERGED" <<PY
import sys
p, new = sys.argv[1], sys.argv[2]
s = open(p).read()
old = [l for l in s.splitlines() if l.startswith("DEFAULT_MODEL_POOL=")]
assert len(old) == 1, f"DEFAULT_MODEL_POOL 行数 {len(old)}"
s = s.replace(old[0], "DEFAULT_MODEL_POOL=" + new, 1)
open(p, "w").write(s)
print("已写入")
PY
