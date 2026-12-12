#!/usr/bin/env bash
# 把 CI 结果写回仓库的 ci-status 分支。
#
# 为什么不用 Actions API / artifact：这台机器上只有手机，没有 token、没有 gh 登录，
# 但 `git fetch` 一直可用。所以「构建发生了什么」必须落在 git 对象里，
# 手机侧 `git ls-remote` 就能判断这次跑没跑、成没成、错在哪一行。
#
#   record.sh <state> <logfile...>
#     state: started | ok | fail | <job名>
set -eu

: "${GITHUB_RUN_ID:?缺少 GITHUB_RUN_ID}"
: "${GITHUB_REPOSITORY:?缺少 GITHUB_REPOSITORY}"
: "${GH_TOKEN:?缺少 GH_TOKEN}"

state="$1"; shift || true

url="https://x-access-token:${GH_TOKEN}@github.com/${GITHUB_REPOSITORY}.git"
tmp="$(mktemp -d)"

if git clone -q --depth 1 --branch ci-status "$url" "$tmp" 2>/dev/null; then
  :
else
  git init -q "$tmp"
  git -C "$tmp" checkout -q -B ci-status
  git -C "$tmp" remote add origin "$url"
fi

mkdir -p "$tmp/runs"

# 每个 job 一份日志；tail 限制体积，手机流量伤不起。
for f in "$@"; do
  [ -f "$f" ] || continue
  out="$tmp/runs/${GITHUB_RUN_ID}-$(basename "$f" .log).log"
  {
    echo "### $(basename "$f")"
    tail -n 900 "$f"
    echo
  } > "$out"
done

# 一行状态，给手机侧快速判定用。
#
# RECORD_NO_STATE=1 表示「这个 job 只回写日志，不参与状态判定」（0.2.159 的前置
# 复现台就是这种）：同一个 run 里 engine / apk 都会写同一个 <run>.json，后来者
# 覆盖前者，多一个写者就会把「最终成功/失败」写成中间状态。
if [ "${RECORD_NO_STATE:-0}" = "1" ]; then
  echo "RECORD_NO_STATE=1：只回写日志，不写状态"
else
  printf '{"run":"%s","state":"%s","ref":"%s","sha":"%s","at":"%s"}\n' \
    "$GITHUB_RUN_ID" "$state" "${GITHUB_REF_NAME:-?}" "$GITHUB_SHA" "$(date -u +%FT%TZ)" \
    > "$tmp/runs/${GITHUB_RUN_ID}.json"
fi

# 只留最近 40 次运行：一个 run 会写 1 个 json + 2-4 个 log，
# 不修剪的话这个分支会随推送次数线性膨胀，手机 fetch 也变慢。
if [ -d "$tmp/runs" ]; then
  ls "$tmp/runs" | sed 's/-.*//' | sort -u | head -n -40 | while read -r old; do
    rm -f "$tmp/runs/${old}"*
  done
fi

git -C "$tmp" add -A
if git -C "$tmp" -c user.name=ci-bot -c user.email=ci-bot@users.noreply.github.com \
     commit -q -m "ci ${GITHUB_RUN_ID} ${state}"; then
  git -C "$tmp" push -q origin HEAD:ci-status
else
  echo "没有变化，跳过推送"
fi
