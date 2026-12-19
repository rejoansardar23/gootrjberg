"""Controls for the required-check aggregator, execution and source policy."""
import json
import pathlib
import subprocess
import unittest

import yaml

import check


class GateTests(unittest.TestCase):
    def test_real_workflow_expression(self):
        cfg = yaml.load(pathlib.Path(".github/workflows/continuous-integration.yml").read_text(), Loader=yaml.BaseLoader)
        job = cfg["jobs"]["verified"]
        self.assertEqual(set(job["needs"]),check.JOBS)
        self.assertIn("always()",job["if"])
        for key, value in [(None,None),("build","failure"),("docker","failure"),("test-unit","failure"),
                           ("policy","cancelled"),("security","skipped"),("lint",None),("lint-prettier","failure")]:
            results = {name: {"result":"success"} for name in check.JOBS}
            if value:
                results[key]["result"] = value
            elif key:
                results.pop(key)
            verdict = subprocess.run(["bash","-euo","pipefail","-c",job["steps"][0]["run"]],
                                     env={"JOB_RESULTS":json.dumps(results),"PATH":check.os.environ["PATH"]},
                                     capture_output=True)
            self.assertEqual(verdict.returncode == 0,key is None,(key,verdict.stderr))
            if key:
                with self.assertRaises(ValueError):
                    check.aggregate(results)
            else:
                check.aggregate(results)

    def test_unit_events(self):
        def run(actions):
            check.validate_unit([json.dumps(dict(Package="a",Test=test,Action=state))
                                 for test,state in actions],{"a"})
        run([("TestA","pass"),("","pass")])
        for actions in [[],[("TestA","fail")],[("TestA","skip")],[("","pass")],[("TestA","pass")]]:
            with self.assertRaises(ValueError):
                run(actions)

    def test_coverage(self):
        for n in [0,84,85,100]:
            lines=[f"a/p.go:1.1,1.9 {n} 1", f"a/p.go:2.1,2.9 {100-n} 0"]
            if n<85:
                with self.assertRaises(ValueError):
                    check.coverage(lines,{"a"})
            else:
                check.coverage(lines,{"a"})

    def test_test_removal(self):
        prior='func TestA(t *testing.T) {if got != want {t.Fatal(got)}}'
        check.compare_test("x_test.go",prior,prior)
        for after in ["", "func TestA(t *testing.T) {}", "func TestA(t *testing.T) {return}"]:
            with self.assertRaises(ValueError):
                check.compare_test("x_test.go",prior,after)
        with self.assertRaises(ValueError):
            check.compare_test("x.feature","Scenario: merge\n Then two pages","Scenario: merge")
        self.assertTrue(check.SUPPRESS.search('t.Skip("disabled")'))
        self.assertTrue(check.UNFINISHED.search('panic("not implemented")'))

    def test_duplicate_api_and_workflow_keys(self):
        for raw, workflow in [
            ('responses: {"201": first, "201": second}', False),
            ("jobs:\n  build:\n    steps: []\n    steps: []", True),
            ("{on: {pull_request: {}}, on: {push: {}}}", True),
        ]:
            with self.subTest(raw=raw), self.assertRaisesRegex(ValueError, "duplicate YAML key"):
                check.load_unique_yaml(raw, workflow=workflow)
        self.assertEqual(check.load_unique_yaml("on: [pull_request]", workflow=True),
                         {"on": ["pull_request"]})
        self.assertEqual(check.load_unique_yaml('{"a":{"201":1},"b":{"201":2}}')["b"]["201"], 2)

    def test_contract(self):
        example = {"paths":{"/merge":{"post":{"responses":{"200":{}}}}}}
        check.compare_api(example,example)
        with self.assertRaises(ValueError):
            check.compare_api(example,{"paths":{"/merge":{"post":{"responses":{"400":{}}}}}})

    def test_contract_uses_local_refs(self):
        check.local_refs({"schema":{"$ref":"#/components/schemas/Job"}})
        with self.assertRaises(ValueError):
            check.local_refs({"schema":{"$ref":"https://example.invalid/schema"}})

    def test_workflow_bypass(self):
        path = pathlib.Path(".github/workflows/continuous-integration.yml")
        for field, value in [("if","false"), ("continue-on-error","true"), ("run","echo skipped")]:
            workflow = yaml.load(path.read_text(), Loader=yaml.BaseLoader)
            check.check_workflow(workflow)
            workflow["jobs"]["test-unit"]["steps"][-1][field] = value
            with self.assertRaises(ValueError):
                check.check_workflow(workflow)

    def test_named_feature_execution(self):
        for feature, (_, names) in check.FEATURES.items():
            package = f"example.org/engine/core/{feature}"
            complete = {(package, test) for test in names.split()}
            check.require_feature_tests({package}, complete)
            complete.pop()
            with self.assertRaises(ValueError):
                check.require_feature_tests({package}, complete | {(package,"TestUnrelated")})
