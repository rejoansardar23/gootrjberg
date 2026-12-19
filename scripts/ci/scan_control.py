"""Confirm the two sample matches stay narrow, including in example files."""
import base64
import hashlib
import json
from pathlib import Path
import subprocess
import sys
import tempfile


def verify(binary, config):
    with tempfile.TemporaryDirectory() as folder:
        root = Path(folder)
        fixtures = root / "fixtures"
        bruno = fixtures / ".bruno/PDF/Template Merge Engine v2/Submit Template Merge v2.bru"
        signed = fixtures / "core/signed/signed_webhook_pipelines_test.go"
        for path in (bruno, signed):
            path.parent.mkdir(parents=True, exist_ok=True)
        output = root / "findings.json"

        def scan(count, paths=None):
            run = subprocess.run(
                [binary, "dir", "--no-banner", "--redact", "--ignore-gitleaks-allow",
                 "--config", config, "--report-path", str(output), "."],
                cwd=fixtures, capture_output=True, text=True,
            )
            if run.returncode != int(count > 0):
                raise ValueError(f"Unexpected scan outcome for {count} test findings: {run.stderr}")
            matches = json.loads(output.read_text())
            if len(matches) != count or any(m["RuleID"] != "generic-api-key" for m in matches):
                raise ValueError(f"Expected {count} fixture findings, saw {len(matches)} in {[m['File'] for m in matches]}")
            if paths and {m["File"] for m in matches} != {str(f.relative_to(fixtures)) for f in paths}:
                raise ValueError("Both fixture paths must remain protected")

        def populate(label, nonce):
            bruno.write_text(f"  Idempotency-Key: {label}\n")
            signed.write_text(f'reqNoConn.Header.Set("Sec-WebSocket-Key", "{nonce}")\n')

        populate("bruno-merge-v2-001", base64.b64encode(b"the sample nonce").decode())
        scan(0)
        bruno.rename(fixtures / "other.bru")
        signed.rename(fixtures / "other.go")
        scan(2, [fixtures / "other.bru", fixtures / "other.go"])
        (fixtures / "other.bru").rename(bruno)
        (fixtures / "other.go").rename(signed)
        populate(base64.urlsafe_b64encode(hashlib.sha256(b"synthetic example").digest()).decode()[:23],
                 base64.b64encode(b"another sample!!").decode())
        scan(2, [bruno, signed])
    print("Checked both public samples, alternate paths and changed values")


if __name__ == "__main__":
    verify(str(Path(sys.argv[1]).resolve()), str(Path(sys.argv[2]).resolve()))
