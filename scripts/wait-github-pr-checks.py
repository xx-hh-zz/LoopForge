#!/usr/bin/env python3
"""Wait for the exact GitHub PR revision produced by a repair iteration.

Exit codes are part of the LoopForge verification-gate contract:
  0  every check passed (neutral/skipped are accepted)
  1  at least one check explicitly failed; the repair loop may run again
  75 the signal is inconclusive (API error, timeout, stale metadata, cancelled)
     and must not trigger an unnecessary code change.
"""

from __future__ import annotations

import argparse
import json
import os
import re
import subprocess
import sys
import time
from pathlib import Path
from typing import Any

PR_URL_RE = re.compile(r"https://github\.com/([A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+)/pull/([0-9]+)")
RESULT_PR_URL_RE = re.compile(
    r"(?im)^\s*-\s*\*\*PR\s*链接\*\*\s*[:：]\s*`?"
    r"(https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+/pull/[0-9]+)"
)
HEAD_SHA_RE = re.compile(r"(?im)^\s*-\s*\*\*head_sha\*\*\s*[:：]\s*`?([0-9a-fA-F]{40})`?")
SUCCESS_STATES = {"SUCCESS", "SUCCEEDED", "NEUTRAL", "SKIPPED"}
PENDING_STATES = {"PENDING", "QUEUED", "IN_PROGRESS", "WAITING", "REQUESTED", "EXPECTED", ""}
FAILURE_STATES = {"FAILURE", "FAILED", "ERROR", "TIMED_OUT", "ACTION_REQUIRED", "STARTUP_FAILURE", "STALE"}
CANCELLED_STATES = {"CANCELLED", "CANCELED"}
SKIP_MARKERS = (".skip_merge", ".skip_repair")


def repair_is_skipped(path: Path) -> bool:
    """A deliberate no-PR result is successful; never poll Checks for N/A.

    An explicit result status wins over marker files so a stale marker cannot
    suppress Checks for a later repair iteration that did create a PR.
    """
    try:
        text = path.read_text(encoding="utf-8")
    except OSError:
        return False
    for line in text.splitlines():
        if "创建或更新状态" not in line:
            continue
        match = re.search(r"\b(success|skipped|failed)\b", line, re.IGNORECASE)
        if match:
            return match.group(1).lower() == "skipped"
    roots = {Path.cwd(), path.parent.resolve(), Path("/workspace")}
    return any((root / marker).is_file() for root in roots for marker in SKIP_MARKERS)


def repair_metadata(path: Path) -> tuple[str, int, str]:
    text = path.read_text(encoding="utf-8")
    # The repair report may mention the original failed PR before the actual
    # repair PR. Prefer the explicitly labeled result field; polling the
    # original PR against the repair SHA otherwise always returns 75.
    labeled = RESULT_PR_URL_RE.search(text)
    match = PR_URL_RE.search(labeled.group(1)) if labeled else PR_URL_RE.search(text)
    if not match:
        raise ValueError("修复产物缺少真实 GitHub PR 链接")
    head = HEAD_SHA_RE.search(text)
    if not head:
        raise ValueError("修复产物缺少完整 head_sha")
    return match.group(1), int(match.group(2)), head.group(1).lower()


def check_state(check: dict[str, Any]) -> str:
    # gh pr checks exposes a normalized bucket. Prefer it over the raw state,
    # then retain a raw-state fallback for older GitHub CLI versions.
    bucket = str(check.get("bucket") or "").strip().lower()
    if bucket in {"pass", "skipping"}:
        return "success"
    if bucket == "pending":
        return "pending"
    if bucket == "fail":
        return "failure"
    if bucket == "cancel":
        return "cancelled"
    state = str(check.get("state") or check.get("conclusion") or "").strip().upper()
    if state in SUCCESS_STATES:
        return "success"
    if state in PENDING_STATES:
        return "pending"
    if state in FAILURE_STATES:
        return "failure"
    if state in CANCELLED_STATES:
        return "cancelled"
    return "unknown"


def classify_checks(checks: list[dict[str, Any]]) -> str:
    if not checks:
        return "pending"
    states = [check_state(check) for check in checks]
    if "failure" in states:
        return "failure"
    if "cancelled" in states or "unknown" in states:
        return "inconclusive"
    if "pending" in states:
        return "pending"
    return "success"


def gh_json(args: list[str], timeout: int) -> tuple[Any, int, str]:
    try:
        result = subprocess.run(
            ["gh", *args], capture_output=True, text=True, timeout=timeout, check=False
        )
    except (OSError, subprocess.TimeoutExpired) as exc:
        return None, 75, str(exc)
    if result.returncode != 0:
        return None, result.returncode, result.stderr.strip()
    try:
        return json.loads(result.stdout), 0, ""
    except json.JSONDecodeError as exc:
        return None, 75, f"GitHub CLI 返回无法解析的 JSON：{exc}"


def print_failures(checks: list[dict[str, Any]]) -> None:
    print("LOOPFORGE_CHECK_OUTCOME=failure")
    for check in checks:
        if check_state(check) != "failure":
            continue
        name = str(check.get("name") or check.get("workflow") or "unnamed check")
        link = str(check.get("link") or check.get("url") or "")
        print(f"FAILED_CHECK={name} {link}".rstrip())


def wait_for_checks(repository: str, number: int, expected_sha: str, deadline: float, interval: int) -> int:
    while True:
        remaining = max(1, min(45, int(deadline - time.monotonic())))
        pr, code, error = gh_json(
            ["pr", "view", str(number), "--repo", repository, "--json", "number,state,url,headRefOid"],
            remaining,
        )
        if code == 0:
            actual_sha = str(pr.get("headRefOid") or "").lower()
            if actual_sha != expected_sha:
                print("LOOPFORGE_CHECK_OUTCOME=inconclusive")
                print(f"PR 当前 head_sha={actual_sha or 'unknown'}，本轮修复产物 head_sha={expected_sha}；请重新提交本轮结果")
                return 75
            checks, check_code, check_error = gh_json(
                ["pr", "checks", str(number), "--repo", repository, "--json", "name,state,link,bucket,workflow"],
                remaining,
            )
            if check_code == 0:
                outcome = classify_checks(checks)
                if outcome == "success":
                    print("LOOPFORGE_CHECK_OUTCOME=success")
                    print(f"PR #{number} 的 {len(checks)} 项检查均已通过，head_sha={expected_sha}")
                    return 0
                if outcome == "failure":
                    print_failures(checks)
                    return 1
                if outcome == "pending":
                    print("PR Checks 仍在执行，继续等待……")
                else:
                    print("LOOPFORGE_CHECK_OUTCOME=inconclusive")
                    print("存在取消或未知状态的检查，不自动修改代码")
                    return 75
            else:
                # `gh pr checks` exits 8 when no checks exist yet. Keep waiting:
                # a just-pushed commit can briefly have no registered checks.
                print(f"暂时无法读取 Checks（exit {check_code}）：{check_error}")
        else:
            print(f"暂时无法读取 PR（exit {code}）：{error}")

        if time.monotonic() >= deadline:
            print("LOOPFORGE_CHECK_OUTCOME=inconclusive")
            print("等待 PR Checks 超时；这不是代码修复失败，请人工检查 GitHub 状态后继续")
            return 75
        time.sleep(max(1, min(interval, int(deadline - time.monotonic()))))


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--result", default="fix-result.md")
    parser.add_argument("--timeout", type=int, default=int(os.getenv("PR_CHECKS_TIMEOUT_SECONDS", "1800")))
    parser.add_argument("--interval", type=int, default=int(os.getenv("PR_CHECKS_INTERVAL_SECONDS", "30")))
    args = parser.parse_args()
    result_path = Path(args.result)
    if repair_is_skipped(result_path):
        print("LOOPFORGE_CHECK_OUTCOME=skipped")
        print("修复节点明确跳过了 PR 创建，无需读取 Checks")
        return 0
    try:
        repository, number, sha = repair_metadata(result_path)
    except (OSError, ValueError) as exc:
        print("LOOPFORGE_CHECK_OUTCOME=inconclusive")
        print(exc)
        return 75
    return wait_for_checks(
        repository, number, sha, time.monotonic() + max(1, args.timeout), max(1, args.interval)
    )


if __name__ == "__main__":
    try:
        sys.exit(main())
    except Exception as exc:
        # Monitor bugs are not evidence that the repaired code failed. Keep
        # them out of the code-repair loop and surface them for a human.
        print("LOOPFORGE_CHECK_OUTCOME=inconclusive")
        print(f"Checks 门禁内部错误（{type(exc).__name__}）：{exc}")
        sys.exit(75)
