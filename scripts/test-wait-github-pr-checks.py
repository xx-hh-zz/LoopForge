#!/usr/bin/env python3
import importlib.util
import json
import os
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

SCRIPT_PATH = Path(__file__).with_name("wait-github-pr-checks.py")
SPEC = importlib.util.spec_from_file_location("wait_github_pr_checks", SCRIPT_PATH)
monitor = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(monitor)


class GitHubPRChecksTest(unittest.TestCase):
    def test_parse_repair_metadata(self):
        with tempfile.TemporaryDirectory() as directory:
            result = Path(directory) / "fix-result.md"
            result.write_text(
                "- **PR 链接**：https://github.com/octo/demo.pull/42\n"
                "- **PR 链接**：https://github.com/octo/demo/pull/42\n"
                f"- **head_sha**: `{'A' * 40}`\n",
                encoding="utf-8",
            )
            self.assertEqual(monitor.repair_metadata(result), ("octo/demo", 42, "a" * 40))

    def test_repair_pr_wins_over_original_pr_url(self):
        with tempfile.TemporaryDirectory() as directory:
            result = Path(directory) / "fix-result.md"
            result.write_text(
                "- original_pr_url: https://github.com/octo/demo/pull/39\n"
                "- **PR 链接**：https://github.com/octo/demo/pull/40\n"
                f"- **head_sha**：{'b' * 40}\n",
                encoding="utf-8",
            )
            self.assertEqual(monitor.repair_metadata(result), ("octo/demo", 40, "b" * 40))

    def test_classify_checks(self):
        self.assertEqual(monitor.classify_checks([]), "pending")
        self.assertEqual(monitor.classify_checks([{"bucket": "pass"}, {"bucket": "skipping"}]), "success")
        self.assertEqual(monitor.classify_checks([{"bucket": "pass"}, {"bucket": "pending"}]), "pending")
        self.assertEqual(monitor.classify_checks([{"bucket": "pending"}, {"bucket": "fail"}]), "failure")
        self.assertEqual(monitor.classify_checks([{"state": "CANCELLED"}]), "inconclusive")
        self.assertEqual(monitor.classify_checks([{"state": "MYSTERY"}]), "inconclusive")

    def run_monitor(self, checks, actual_sha=None):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            result = root / "fix-result.md"
            expected_sha = "a" * 40
            result.write_text(
                f"- **PR 链接**：https://github.com/octo/demo/pull/42\n- **head_sha**：{expected_sha}\n",
                encoding="utf-8",
            )
            fake = root / "gh"
            fake.write_text(
                "#!/usr/bin/env python3\n"
                "import json, os, sys\n"
                "if 'view' in sys.argv:\n"
                "    print(json.dumps({'number': 42, 'headRefOid': os.environ['FAKE_HEAD_SHA']}))\n"
                "else:\n"
                "    print(os.environ['FAKE_CHECKS'])\n",
                encoding="utf-8",
            )
            fake.chmod(0o700)
            env = dict(os.environ)
            env.update({
                "PATH": str(root) + os.pathsep + env["PATH"],
                "FAKE_HEAD_SHA": actual_sha or expected_sha,
                "FAKE_CHECKS": json.dumps(checks),
            })
            return subprocess.run(
                ["python3", str(SCRIPT_PATH), "--result", str(result), "--timeout", "1", "--interval", "1"],
                capture_output=True,
                text=True,
                env=env,
                timeout=10,
                check=False,
            )

    def test_skipped_repair_succeeds_without_calling_github(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            result = root / "fix-result.md"
            result.write_text(
                "- **PR 链接**：N/A\n- **head_sha**：N/A\n"
                "- **创建或更新状态**：skipped\n",
                encoding="utf-8",
            )
            (root / ".skip_merge").write_text("没有可修复差异", encoding="utf-8")
            env = dict(os.environ)
            env["PATH"] = str(root)  # No gh executable: a lookup would fail the test.
            completed = subprocess.run(
                [sys.executable, str(SCRIPT_PATH), "--result", str(result)],
                capture_output=True,
                text=True,
                env=env,
                timeout=10,
                check=False,
            )
            self.assertEqual(completed.returncode, 0, completed.stdout + completed.stderr)
            self.assertIn("LOOPFORGE_CHECK_OUTCOME=skipped", completed.stdout)

    def test_explicit_pr_result_wins_over_stale_skip_marker(self):
        with tempfile.TemporaryDirectory() as directory:
            root = Path(directory)
            result = root / "fix-result.md"
            result.write_text(
                "- **PR 链接**：https://github.com/octo/demo/pull/42\n"
                "- **创建或更新状态**：success\n",
                encoding="utf-8",
            )
            (root / ".skip_merge").write_text("stale", encoding="utf-8")
            self.assertFalse(monitor.repair_is_skipped(result))

    def test_missing_pr_without_skip_is_inconclusive(self):
        with tempfile.TemporaryDirectory() as directory:
            result = Path(directory) / "fix-result.md"
            result.write_text("- **PR 链接**：N/A\n", encoding="utf-8")
            completed = subprocess.run(
                ["python3", str(SCRIPT_PATH), "--result", str(result)],
                capture_output=True,
                text=True,
                timeout=10,
                check=False,
            )
            self.assertEqual(completed.returncode, 75, completed.stdout + completed.stderr)
            self.assertIn("LOOPFORGE_CHECK_OUTCOME=inconclusive", completed.stdout)

    def test_success_and_explicit_failure_exit_codes(self):
        succeeded = self.run_monitor([{"name": "unit", "bucket": "pass"}])
        self.assertEqual(succeeded.returncode, 0, succeeded.stdout + succeeded.stderr)
        self.assertIn("LOOPFORGE_CHECK_OUTCOME=success", succeeded.stdout)

        failed = self.run_monitor([{"name": "unit", "bucket": "fail", "link": "https://example.invalid/failed"}])
        self.assertEqual(failed.returncode, 1, failed.stdout + failed.stderr)
        self.assertIn("FAILED_CHECK=unit", failed.stdout)

    def test_stale_or_pending_checks_never_trigger_code_repair(self):
        stale = self.run_monitor([{"bucket": "pass"}], actual_sha="b" * 40)
        self.assertEqual(stale.returncode, 75, stale.stdout + stale.stderr)

        pending = self.run_monitor([{"name": "unit", "bucket": "pending"}])
        self.assertEqual(pending.returncode, 75, pending.stdout + pending.stderr)
        self.assertIn("不是代码修复失败", pending.stdout)


if __name__ == "__main__":
    unittest.main()
