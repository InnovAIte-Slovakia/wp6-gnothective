"""EN UI baseline gate wrapper (issue #314).

Kontrakt: `go run ./ci/enuibaseline -check` je blocking CI gate (job
`ui-baseline`). Tento test ho spúšťa lokálne, aby regresia textu padla aj v
pytest sade bez GitLab pipeline. Vyžaduje Go toolchain (repo je Go projekt).
"""
import subprocess
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]


def test_en_ui_baseline_gate_passes():
    proc = subprocess.run(
        ["go", "run", "./ci/enuibaseline", "-check"],
        cwd=REPO_ROOT,
        capture_output=True,
        text=True,
        timeout=300,
    )
    assert proc.returncode == 0, (
        f"enuibaseline -check zlyhal (exit {proc.returncode})\n"
        f"--- stdout ---\n{proc.stdout}\n--- stderr ---\n{proc.stderr}"
    )


# Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
