"""Exercise real compiler, race runner and HTTP failures in an isolated Go module."""
import contextlib
import io
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest

import yaml

import check


SOURCE = """package fixture

import "net/http"

func count() int { return 2 }

func respond(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusCreated) }
"""

UNIT = """package fixture

import "testing"

func TestPageCount(t *testing.T) {
    if count() != 2 { t.Fatal("unexpected page count") }
}
"""

INTEGRATION = """//go:build integration

package fixture

import (
    "net/http"
    "net/http/httptest"
    "testing"
)

func TestCreate(t *testing.T) {
    s := httptest.NewServer(http.HandlerFunc(respond))
    defer s.Close()
    r, err := s.Client().Post(s.URL, "text/plain", nil)
    if err != nil { t.Fatal(err) }
    defer r.Body.Close()
    if r.StatusCode != http.StatusCreated { t.Fatalf("unexpected status %d", r.StatusCode) }
}
"""


class ExecutionTests(unittest.TestCase):
    def test_real_execution(self):
        workflow = yaml.load(Path(".github/workflows/continuous-integration.yml").read_text(), Loader=yaml.BaseLoader)
        script = workflow["jobs"]["verified"]["steps"][0]["run"]
        with tempfile.TemporaryDirectory() as root:
            work = Path(root)
            (work / "go.mod").write_text("module fixture\n\ngo 1.23\n")
            (work / "count_test.go").write_text(UNIT)
            (work / "http_test.go").write_text(INTEGRATION)

            def invoke(*args):
                return subprocess.run(["go", *args], cwd=work, capture_output=True, text=True,
                                      env={**os.environ, "GOWORK":"off","GOPROXY":"off"}, timeout=180)

            for name, source, failure in [
                ("valid", SOURCE, ""),
                ("build", SOURCE.replace("return 2", "return missingName"), "undefined: missingName"),
                ("test-unit", SOURCE.replace("return 2", "return 1"), "unexpected page count"),
                ("docker", SOURCE.replace("StatusCreated", "StatusBadRequest"), "unexpected status 400"),
            ]:
                with self.subTest(name):
                    (work / "fixture.go").write_text(source)
                    results = {k: {"result":"success"} for k in check.JOBS}
                    for job, args in [
                        ("build", ["build","./..."]),
                        ("test-unit", ["test","-count=1","-race","-json","./..."]),
                        ("docker", ["test","-count=1","-tags=integration","-run","^TestCreate$","-v","./..."]),
                    ]:
                        result = invoke(*args)
                        output = result.stdout + result.stderr
                        if result.returncode:
                            self.assertEqual(job,name,output)
                            self.assertIn(failure,output)
                            if job == "test-unit":
                                with self.assertRaises(ValueError), contextlib.redirect_stdout(io.StringIO()):
                                    check.validate_unit(result.stdout.splitlines(), {"fixture"})
                            results[job]["result"] = "failure"
                            break
                        if job == "test-unit":
                            check.validate_unit(result.stdout.splitlines(), {"fixture"})
                        if job == "docker":
                            self.assertIn("--- PASS: TestCreate",output)
                    outcome = subprocess.run(["bash","-euo","pipefail","-c",script], capture_output=True,
                                             env={**os.environ,"JOB_RESULTS":json.dumps(results)})
                    self.assertEqual(outcome.returncode == 0, name=="valid", outcome.stderr)
