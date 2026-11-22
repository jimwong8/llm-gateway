#!/usr/bin/env python3
"""Lease (claim) on the LLM Gateway host — 谁想动网关，先认领。

为什么需要它
------------
2026-11-22：两个 Hermes 会话并行做同一个 council 优化项目，都改 .env、都用
deploy-safe.sh、都在重启实例。40 分钟里二进制换了 4 次手，一次正在跑的
council 评审被滚动重启掐死，一串 502 看起来像 council 缺陷，其实不是。

flock 只能保证"同一时刻只有一个部署"，管不住"A 在改 .env 时 B 部署"或
"A 直接 systemctl restart 时 B 在构建"。租约是对**整机变更权**的认领：
拿到才允许动配置/部署/重启，否则停手并报告持有者是誰、在做什么。

语义
----
- 租约是一个 JSON 文件 + 一把 flock 串行化"检查并写入"，原子替换落盘。
- 有 TTL：持有者崩了不会把后来者永久挡在外面，过期即自动释放。
- 只有持有者能 release；`force-release` 需要显式 `--yes`，用于人工救火。
- 身份按**会话**判定，但下游脚本走 `require`（只确认主机被认领、不校验身份）：
  deploy-safe.sh 以 jimwong 认领，随后 sudo 调用的部署器以 root 运行，
  不能因为 uid 不同就把同一次部署判成"别人持有"而自锁。

退出码
------
  0  成功（acquire/status/extend/release）
  3  已有活跃租约，且不属于调用者
  4  参数错误
  5  其他失败
"""
from __future__ import annotations

import argparse
import fcntl
import getpass
import json
import math
import os
import re
import socket
import sys
import tempfile
import time
from pathlib import Path

DEFAULT_LEASE = "/home/jimwong/.llm-gateway/lease.json"
DEFAULT_TTL = 1800  # 30 分钟：足够一次构建+滚动替换+验证，又不至于卡死后来者
TTL_MAX = 24 * 3600


def _positive_ttl(value: str) -> int:
    """TTL 必须是 1..86400 的整数。

    <=0 会造出立即过期/语义混乱的租约；过大的值没有意义（也没人真的持有一天）。
    """
    try:
        v = int(value)
    except ValueError as exc:
        raise argparse.ArgumentTypeError("TTL 必须是整数") from exc
    if v <= 0 or v > TTL_MAX:
        raise argparse.ArgumentTypeError(f"TTL 必须在 1..{TTL_MAX} 秒之间")
    return v


def _now() -> float:
    return time.time()


class LeaseError(Exception):
    """租约状态不可信 —— 一律按占用中处理，绝不放行。

    这是本工具最重要的一条：`acquire` 的语义是"确认没有活跃租约才写入"。
    把"读不到/读坏了"当成"没有"就是 fail-open，正好打开它本要防的那类事故
    （两个会话同时改同一台机器）。所以只有 FileNotFoundError 表示"没有租约"，
    其余一切异常都往上抛，由 main() 返回非 0。
    """


def _reject_constant(c: str):
    # NaN/Infinity 会让 `now < exp` 恒假（NaN）或永不过期（Infinity）
    raise ValueError(f"非法 JSON 常量 {c}")


def _read(path: Path) -> dict | None:
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return None
    except OSError as exc:
        raise LeaseError(f"无法读取租约 {path}: {exc}") from exc

    try:
        data = json.loads(text, parse_constant=_reject_constant)
    except ValueError as exc:
        raise LeaseError(f"租约文件 {path} 已损坏: {exc}") from exc

    if not isinstance(data, dict):
        raise LeaseError(f"租约文件 {path} 顶层不是对象: {type(data).__name__}")
    exp = data.get("expires_at")
    # 必须有限：json.loads("1e999") 直接得到 inf，parse_constant 拦不住；
    # inf 会让租约永不过期，等于把后来者永久挡在门外。
    if (not isinstance(exp, (int, float)) or isinstance(exp, bool)
            or not math.isfinite(exp)):
        raise LeaseError(f"租约文件 {path} 的 expires_at 无效: {exp!r}")
    st = data.get("started_at")
    if st is not None and (not isinstance(st, (int, float))
                           or isinstance(st, bool) or not math.isfinite(st)):
        raise LeaseError(f"租约文件 {path} 的 started_at 无效: {st!r}")
    return data


def _is_live(lease: dict | None, now: float) -> bool:
    """过期即视为不存在——这是防"持有者崩溃后永久占位"的兜底。"""
    if not lease:
        return False
    exp = lease.get("expires_at")
    return isinstance(exp, (int, float)) and now < float(exp)


def _identity() -> str:
    """调用者身份，跨多次调用都要一致，否则自己会把自己当外人。

    优先级：显式 GW_LEASE_SESSION/--session > Hermes 环境变量 > 沿 /proc 父链找
    `local-<hash>` 会话号 > tmux 窗格 > 终端 > 用户@主机。
    """
    v = os.environ.get("GW_LEASE_SESSION")
    if v:
        return v
    for env in ("HERMES_SESSION_ID", "HERMES_CONVERSATION_ID", "CHAOS_SESSION",
                "TERM_SESSION_ID"):
        v = os.environ.get(env)
        if v:
            return f"{getpass.getuser()}@{socket.gethostname()}:{v}"
    try:
        pid = os.getppid()
        for _ in range(8):
            if pid <= 1:
                break
            cmd = Path(f"/proc/{pid}/cmdline").read_bytes().replace(b"\x00", b" ").decode(
                "utf-8", "replace")
            m = re.search(r"local-[0-9a-f]{32,}", cmd)
            if m:
                return f"{getpass.getuser()}@{socket.gethostname()}:{m.group(0)}"
            stat = Path(f"/proc/{pid}/stat").read_text(encoding="utf-8",
                                                       errors="replace")
            pid = int(stat.rsplit(")", 1)[1].split()[1])
    except (OSError, ValueError, IndexError):
        pass
    if os.environ.get("TMUX_PANE"):
        return f"{getpass.getuser()}@{socket.gethostname()}:pane{os.environ['TMUX_PANE']}"
    try:
        tty = os.ttyname(sys.stdin.fileno())
    except (OSError, ValueError, AttributeError):
        # stdin 可能是 None（嵌入式调用）或 fd 非法
        tty = "no-tty"
    return f"{getpass.getuser()}@{socket.gethostname()}:{tty}"


def _display_owner() -> str:
    """给对方看的持有者描述。"""
    return _identity()


def _fmt_human(ts: float) -> str:
    return time.strftime("%F %T", time.localtime(ts))


class LeaseBusy(Exception):
    def __init__(self, lease: dict):
        self.lease = lease
        super().__init__("lease held")

    def render(self) -> str:
        L = self.lease
        left = max(0.0, float(L.get("expires_at", 0)) - _now())
        return "\n".join([
            "已有活跃的网关变更租约 —— 停手，不要并行改配置或部署。",
            f"  持有者 : {L.get('owner', '?')}",
            f"  用途   : {L.get('purpose', '(未说明)')}",
            f"  开始于 : {_fmt_human(float(L.get('started_at', 0)))}"
            f"（剩余 {left/60:.1f} 分钟）",
            f"  文件   : {L.get('_path', '?')}",
            "",
            "要么等它到期/结束，要么用 `gw-lease status` 确认对方是否还活着，",
            "确实需要抢过来时用 `gw-lease force-release --yes`。",
        ])


def _locked(path: Path):
    """串行化"读-判断-写"，否则两个进程会同时认定自己拿到了。"""
    path.parent.mkdir(parents=True, exist_ok=True)
    lock_path = path.with_suffix(path.suffix + ".lock")
    fd = os.open(lock_path, os.O_CREAT | os.O_RDWR, 0o644)
    deadline = time.time() + 10
    while True:
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
            break
        except OSError:
            if time.time() > deadline:
                os.close(fd)          # 别把 fd 漏在异常路径上
                raise LeaseError("等待租约锁超时（可能有进程卡在持锁中）")
            time.sleep(0.05)
    return fd


def _atomic_write(path: Path, data: dict) -> None:
    fd, tmp = tempfile.mkstemp(dir=str(path.parent), prefix=".lease-", suffix=".tmp")
    try:
        try:
            fh = os.fdopen(fd, "w", encoding="utf-8")
        except Exception:
            os.close(fd)          # fdopen 失败不能把 fd 漏掉
            raise
        with fh:
            json.dump(data, fh, ensure_ascii=False, indent=2)
            fh.write("\n")
        os.replace(tmp, path)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


def cmd_acquire(args) -> int:
    path = Path(args.file)
    now = _now()
    fd = _locked(path)
    try:
        cur = _read(path)
        if _is_live(cur, now):
            if cur.get("owner") == _identity():
                # 同一个调用者重复 acquire：总是续租，不算冲突。
                # --purpose-override 只用于顺手更新"用途"，不该变成互相拒绝
                # （原实现带它就往 LeaseBusy 走，等于这个开关根本不可用）。
                if args.purpose_override and args.purpose:
                    cur["purpose"] = args.purpose
                ttl = args.ttl
                cur["expires_at"] = now + ttl
                cur["extended_at"] = now
                _atomic_write(path, cur)
                print(f"续租成功（同一持有者），新到期 {_fmt_human(cur['expires_at'])}")
                return 0
            err = LeaseBusy(dict(cur, _path=str(path)))
            print(err.render(), file=sys.stderr)
            return 3
        lease = {
            "owner": _identity(),
            "purpose": args.purpose or "(未说明)",
            "pid": os.getpid(),
            "started_at": now,
            "expires_at": now + args.ttl,
            "ttl_seconds": args.ttl,
        }
        _atomic_write(path, lease)
        print(f"已取得网关变更租约，到期 {_fmt_human(lease['expires_at'])} "
              f"（TTL {args.ttl}s）")
        print(f"  持有者 : {_display_owner()}")
        print(f"  用途   : {lease['purpose']}")
        print("  结束时请运行 `gw-lease release`；进程被强杀也会因 TTL 自动过期。")
        return 0
    finally:
        os.close(fd)


def cmd_extend(args) -> int:
    path = Path(args.file)
    now = _now()
    fd = _locked(path)
    try:
        cur = _read(path)
        if not _is_live(cur, now):
            print("没有活跃租约可续。", file=sys.stderr)
            return 5
        if cur.get("owner") != _identity():
            print(LeaseBusy(dict(cur, _path=str(path))).render(), file=sys.stderr)
            return 3
        cur["expires_at"] = now + args.ttl
        cur["extended_at"] = now
        _atomic_write(path, cur)
        print(f"已续租至 {_fmt_human(cur['expires_at'])}")
        return 0
    finally:
        os.close(fd)


def cmd_release(args) -> int:
    path = Path(args.file)
    now = _now()
    fd = _locked(path)
    try:
        cur = _read(path)
        if not cur:
            print("本来就没有租约。")
            return 0
        if cur.get("owner") != _identity() and not args.force:
            print(LeaseBusy(dict(cur, _path=str(path))).render(), file=sys.stderr)
            print("（不是你的租约；如确需强制释放用 --force。）", file=sys.stderr)
            return 3
        path.unlink(missing_ok=True)
        print(f"已释放租约（原持有者 {cur.get('owner', '?')}）。")
        return 0
    finally:
        os.close(fd)


def cmd_require(args) -> int:
    """只检查"这台主机已被认领"，不校验身份。

    给被 sudo 调用的下游脚本用：deploy-safe.sh 以 jimwong 认领，随后以 root
    运行的部署器只需确认主机正处于某人的变更中即可，不需要（也不应该）能
    代替认领者续租或释放。
    """
    cur = _read(Path(args.file))
    if _is_live(cur, _now()):
        print(f"主机已被认领（持有者 {cur.get('owner', '?')}，"
              f"用途 {cur.get('purpose', '?')}）—— 允许变更。")
        return 0
    print("这台主机当前没有任何变更租约 —— 先 `gw-lease acquire` 再动配置/部署。",
          file=sys.stderr)
    print("（防止两个会话并发改同一台机器：2026-11-22 的事故就是这么来的）",
          file=sys.stderr)
    return 3


def cmd_status(args) -> int:
    path = Path(args.file)
    cur = _read(path)
    if not _is_live(cur, _now()):
        print("无活跃租约 —— 现在可以安全地改配置/部署。")
        if cur:
            print(f"（有一条已过期记录，到期于 "
                  f"{_fmt_human(float(cur.get('expires_at', 0)))}，"
                  f"持有者 {cur.get('owner', '?')}）")
        return 0
    left = float(cur["expires_at"]) - _now()
    print(f"活跃租约：{cur.get('owner', '?')}")
    print(f"  用途     : {cur.get('purpose', '(未说明)')}")
    print(f"  开始于   : {_fmt_human(float(cur.get('started_at', 0)))}")
    print(f"  到期于   : {_fmt_human(float(cur['expires_at']))}（剩 {left/60:.1f} 分钟）")
    print(f"  文件     : {path}")
    if cur.get("owner") == _identity():
        print("  这是你持有的租约。")
        return 0
    print("  不是你持有的 —— 不要动网关配置/部署。")
    return 3


def cmd_force_release(args) -> int:
    if not args.yes:
        print("拒绝执行：force-release 会抢走别人的变更权。确认要打乱对方就加 --yes。",
              file=sys.stderr)
        return 4
    path = Path(args.file)
    fd = _locked(path)
    try:
        try:
            cur = _read(path)
        except LeaseError as exc:
            # 这是唯一的人工救援路径，绝不能因为文件坏了就失效
            print(f"gw-lease: 租约不可读，仍按 --yes 强制删除: {exc}", file=sys.stderr)
            cur = None
        path.unlink(missing_ok=True)
        if cur:
            print(f"已强制清除租约（原持有者 {cur.get('owner', '?')}，"
                  f"用途 {cur.get('purpose', '?')}）。")
        else:
            print("本来就没有租约（或已不可读）。")
        return 0
    finally:
        os.close(fd)


def _hoist(argv: list[str], flags: tuple[str, ...] = ("--file", "--session")) -> list[str]:
    """把 --file/--session 提到子命令之前。

    argparse 的全局选项必须在子命令前，但人自然会写 `gw-lease status --file x`。
    与其要求用户记顺序，不如两种都接受。
    """
    head: list[str] = []
    rest: list[str] = []
    i = 0
    while i < len(argv):
        a = argv[i]
        matched = None
        if a in flags and i + 1 < len(argv):
            matched = [a, argv[i + 1]]
            i += 2
        else:
            for f in flags:
                if a.startswith(f + "="):
                    matched = [a]
                    i += 1
                    break
        if matched:
            head.extend(matched)
        else:
            rest.append(a)
            i += 1
    return head + rest


class _Parser(argparse.ArgumentParser):
    """参数错误统一返回 4，与模块文档的退出码契约一致（argparse 默认是 2）。"""

    def error(self, message):
        self.print_usage(sys.stderr)
        print(f"{self.prog}: 参数错误: {message}", file=sys.stderr)
        raise SystemExit(4)


def main(argv: list[str] | None = None) -> int:
    ap = _Parser(prog="gw-lease", description=__doc__,
                 formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--file", default=os.environ.get("GW_LEASE_FILE", DEFAULT_LEASE),
                    help=f"租约文件路径（默认 {DEFAULT_LEASE}，可用 GW_LEASE_FILE 覆盖）")
    ap.add_argument("--session", default="",
                    help="显式指定所有者会话标识（最可靠；不设则自动识别）")
    sub = ap.add_subparsers(dest="cmd", required=True, parser_class=_Parser)

    p = sub.add_parser("acquire", help="认领变更权")
    p.add_argument("--ttl", type=_positive_ttl, default=DEFAULT_TTL,
                    help=f"秒，1..{TTL_MAX}（默认 {DEFAULT_TTL}）")
    p.add_argument("--purpose", default="", help="这次要做什么，给对方看的")
    p.add_argument("--purpose-override", action="store_true",
                   help="调试用：同一所有者也强制重写用途")
    p.set_defaults(func=cmd_acquire)

    p = sub.add_parser("extend", help="续租")
    p.add_argument("--ttl", type=_positive_ttl, default=DEFAULT_TTL)
    p.set_defaults(func=cmd_extend)

    p = sub.add_parser("release", help="释放变更权")
    p.add_argument("--force", action="store_true", help="释放不属于自己的租约")
    p.set_defaults(func=cmd_release)

    p = sub.add_parser("require", help="确认主机已被认领（给下游脚本用）")
    p.set_defaults(func=cmd_require)

    p = sub.add_parser("status", help="查看当前租约")
    p.set_defaults(func=cmd_status)

    p = sub.add_parser("force-release", help="强制清除（需 --yes）")
    p.add_argument("--yes", action="store_true")
    p.set_defaults(func=cmd_force_release)

    args = ap.parse_args(_hoist(list(sys.argv[1:] if argv is None else argv)))
    if args.session:
        os.environ["GW_LEASE_SESSION"] = args.session
    try:
        return args.func(args)
    except LeaseError as exc:
        # fail-closed：宁可报错让人工处理，也不能放行
        print(f"gw-lease: {exc}", file=sys.stderr)
        print("租约状态不可信，按占用中处理 —— 不要动网关，先人工确认。",
              file=sys.stderr)
        return 5
    except BrokenPipeError:
        return 0
    except Exception as exc:  # 兑现文档里的"其他失败 = 5"
        if os.environ.get("GW_LEASE_DEBUG"):
            raise
        print(f"gw-lease: 内部错误 {type(exc).__name__}: {exc}", file=sys.stderr)
        print("设 GW_LEASE_DEBUG=1 可看完整 traceback。", file=sys.stderr)
        return 5


if __name__ == "__main__":
    sys.exit(main())
