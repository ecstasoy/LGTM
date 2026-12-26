"""Compare production advisories from two committed lockfiles using the same pnpm."""
import json
from pathlib import Path
import subprocess
import sys
import tempfile


def audit(lockfile):
    # Only the lockfile is needed. Ignore project scripts, pnpm settings and audit exceptions.
    with tempfile.TemporaryDirectory() as tmp:
        Path(tmp, "pnpm-lock.yaml").write_bytes(lockfile)
        Path(tmp, "package.json").write_text('{"packageManager":"pnpm@10.33.4"}')
        result = subprocess.run(
            ["pnpm", "audit", "--prod", "--json", "--registry=https://registry.npmjs.org"],
            cwd=tmp, stdout=subprocess.PIPE, timeout=120,
        )
    if result.returncode not in (0, 1):
        raise RuntimeError(f"pnpm audit exited {result.returncode}.")
    try:
        report = json.loads(result.stdout)
    except json.JSONDecodeError as exc:
        raise RuntimeError("Expected JSON from pnpm audit.") from exc
    advisories = report.get("advisories") if isinstance(report, dict) else None
    if (not isinstance(advisories, dict) or "error" in report
            or result.returncode != int(bool(advisories))):
        raise RuntimeError("Incomplete pnpm audit. Check registry access and retry.")
    findings = set()
    for advisory in advisories.values():
        identifier = advisory.get("github_advisory_id") or advisory.get("id")
        if not identifier or not advisory.get("module_name") or not advisory.get("findings"):
            raise ValueError("Incomplete advisory in audit response")
        for finding in advisory["findings"]:
            if not finding.get("version"):
                raise ValueError("Missing affected version in audit response")
            findings.add((advisory["module_name"], finding["version"], str(identifier)))
    return findings


def compare(base, head):
    def lock(ref):
        try:
            return subprocess.check_output(["git", "show", f"{ref}:frontend/pnpm-lock.yaml"])
        except subprocess.CalledProcessError as exc:
            raise SystemExit(f"Cannot read frontend/pnpm-lock.yaml at {ref}.") from exc

    before = None if base == "0" * 40 else lock(base)
    after = lock(head)
    if before == after:
        print("Production audit skipped: unchanged frontend lockfile.")
        return 0
    current = audit(after)
    previous = audit(before) if before is not None else set()
    added = current - previous
    print(f"Production audit: {len(current)} affected version/advisory pairs, {len(added)} new.")
    for package, version, advisory in sorted(added):
        print(f"New finding: {package}@{version} {advisory}")
    return int(bool(added))


if __name__ == "__main__":
    if len(sys.argv) != 3:
        sys.exit(f"Usage: {sys.argv[0]} <base-sha> <head-sha>")
    try:
        sys.exit(compare(*sys.argv[1:]))
    except (OSError, RuntimeError, ValueError, subprocess.TimeoutExpired) as exc:
        sys.exit(f"Production audit failed: {exc}")
