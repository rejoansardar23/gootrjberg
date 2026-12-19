"""Check the ruleset independently of credentials or network access."""
import copy
from pathlib import Path
import unittest

import yaml

import check
import protection


class ProtectionTests(unittest.TestCase):
    def test_statuses_and_sources(self):
        workflow = yaml.load(Path(".github/workflows/continuous-integration.yml").read_text(), Loader=yaml.BaseLoader)
        jobs = workflow["jobs"]
        required = {jobs[j]["name"] for j in check.JOBS | {"verified"}}
        self.assertEqual(required, protection.CHECKS)
        good = [{"name": name, "app": {"slug":"github-actions","id":23}, "conclusion":"success"} for name in required]
        self.assertEqual(protection.verified_app(good),23)
        for runs in [good[:-1],good+good[:1],good[:-1]+[dict(good[-1],conclusion="skipped")],
                     good[:-1]+[dict(good[-1],app={"slug":"unknown","id":23})]]:
            with self.assertRaises(ValueError):
                protection.verified_app(runs)

    def test_protection_drift(self):
        expected = protection.proposal(23)
        protection.verify(expected,expected)
        for mutate in [
            lambda r: r.update(enforcement="disabled"),
            lambda r: r["bypass_actors"].append({"actor_type":"User"}),
            lambda r: r["rules"].pop(1),
            lambda r: r["rules"][2]["parameters"].update(required_approving_review_count=0),
            lambda r: r["rules"][3]["parameters"].update(strict_required_status_checks_policy=False),
            lambda r: r["rules"][3]["parameters"]["required_status_checks"].pop(),
        ]:
            changed = copy.deepcopy(expected)
            mutate(changed)
            with self.assertRaises(ValueError):
                protection.verify(changed,expected)
