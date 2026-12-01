#!/usr/bin/env python3
"""Render the values the backup proof scripts generate, through helm template.

hack/backup-restore-proof.sh and hack/backup-logs-traces-proof.sh are
one-off Docker proofs, so nothing in CI runs them and nothing notices when
the chart drops a key they still generate. This takes each script's own
values heredoc, fills its `$placeholder`s from the script's own assignments
(`bucket=...`, `s3=...`), and renders the chart with the real `helm template`.
No Docker, no cluster: only the render is exercised, which is the step that
failed when notifications.slack.webhookSecret was removed.

Usage: python3 hack/check-backup-proof-values.py [script ...]
With no arguments, checks both proof scripts.
"""

import pathlib
import re
import subprocess
import sys
import tempfile

ROOT = pathlib.Path(__file__).resolve().parent.parent
CHART = ROOT / "charts" / "observability-stack"
DEFAULT_SCRIPTS = [
    ROOT / "hack" / "backup-restore-proof.sh",
    ROOT / "hack" / "backup-logs-traces-proof.sh",
]
HEREDOC = re.compile(r'cat > "\$work/values\.yaml" <<EOF\n(.*?)\nEOF\n', re.S)
ASSIGN = re.compile(r"^([a-z_][a-z0-9_]*)=(.*)$", re.M)
PLACEHOLDER = re.compile(r"\$([a-z_][a-z0-9_]*)")


def values_of(script: pathlib.Path) -> str:
    source = script.read_text()
    found = HEREDOC.search(source)
    if not found:
        raise SystemExit(f"{script}: no `cat > \"$work/values.yaml\" <<EOF` block found")
    assigns = dict(ASSIGN.findall(source))
    values = found.group(1)

    def fill(match: re.Match) -> str:
        name = match.group(1)
        if name not in assigns:
            raise SystemExit(f"{script}: values use ${name}, which the script does not assign")
        return assigns[name]

    return PLACEHOLDER.sub(fill, values)


def main() -> int:
    scripts = [pathlib.Path(arg) for arg in sys.argv[1:]] or DEFAULT_SCRIPTS
    failed = False
    with tempfile.TemporaryDirectory(prefix="backup-proof-values.") as work:
        for script in scripts:
            values_file = pathlib.Path(work) / f"{script.stem}.yaml"
            values_file.write_text(values_of(script))
            result = subprocess.run(
                ["helm", "template", "proof", str(CHART), "--values", str(values_file)],
                capture_output=True,
                text=True,
            )
            if result.returncode != 0:
                failed = True
                print(f"{script.name}: values do not render:\n{result.stderr}", file=sys.stderr)
            else:
                print(f"{script.name}: values render OK")
    return 1 if failed else 0


if __name__ == "__main__":
    sys.exit(main())
