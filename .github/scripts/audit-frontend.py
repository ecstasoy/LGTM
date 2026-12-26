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
    report = json.loads(result.stdout)
    advisories = report["advisories"]
    if "error" in report or result.returncode != int(bool(advisories)):
        raise RuntimeError("Incomplete pnpm audit. Check registry access and retry.")
    findings = set()
    for advisory in advisories.values():
        if not advisory["findings"]:
            raise ValueError("Missing affected versions in audit response")
        for finding in advisory["findings"]:
            findings.add((advisory["module_name"], finding["version"], advisory["github_advisory_id"] or str(advisory["id"])))
    return findings


def compare(base, head):
    def lock(ref):
        return subprocess.check_output(["git", "show", f"{ref}:frontend/pnpm-lock.yaml"])

    before, after = lock(base), lock(head)
    if before == after:
        print("Production audit skipped: unchanged frontend lockfile.")
        return 0
    current = audit(after)
    previous = audit(before) if current else set()
    added = current - previous
    print(f"Production audit: {len(current)} affected version/advisory pairs, {len(added)} new.")
    for package, version, advisory in sorted(added):
        print(f"New finding: {package}@{version} {advisory}")
    return int(bool(added))


if __name__ == "__main__":
    sys.exit(compare(*sys.argv[1:]))
