"""Run with python3 .github/scripts/audit-frontend_test.py."""
import json
from pathlib import Path
import runpy
import subprocess
import unittest
from unittest.mock import patch


script = runpy.run_path(str(Path(__file__).with_name("audit-frontend.py")))


def report(version):
    data = {"module_name": "example", "github_advisory_id": "GHSA-example", "findings": [{"version": version}]}
    return subprocess.CompletedProcess([], 1, json.dumps({"advisories": {"1": data}}))


@patch("subprocess.check_output", side_effect=[b"base", b"head"])
@patch("subprocess.run")
class AuditTests(unittest.TestCase):
    def test_unchanged_lock(self, run, git):
        git.side_effect = [b"same", b"same"]
        self.assertEqual(script["compare"]("base", "head"), 0)
        run.assert_not_called()

    def test_existing_finding(self, run, git):
        run.return_value = report("1.0.0")
        self.assertEqual(script["compare"]("base", "head"), 0)

    def test_new_version_despite_same_count(self, run, git):
        run.side_effect = [report("1.1.0"), report("1.0.0")]
        self.assertEqual(script["compare"]("base", "head"), 1)

    def test_registry_failure(self, run, git):
        run.return_value = subprocess.CompletedProcess([], 1, '{"error":"offline","advisories":{}}')
        with self.assertRaises(RuntimeError):
            script["compare"]("base", "head")


if __name__ == "__main__":
    unittest.main()
