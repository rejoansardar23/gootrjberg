"""Manage one additive main ruleset via an authenticated administrator's gh CLI.

Never run with a privileged token in a checkout supplied by a contributor.
The default prints a proposal. No existing rules or bypasses are modified.
"""
import argparse
import json
import subprocess

REPO = "rejoansardar23/gootrjberg"
NAME = "Verified changes to main"
CHECKS = {
    "Build Go packages", "Run unit tests", "Container integration and end-to-end",
    "Lint Golang codebase", "Lint non-Golang codebase", "Workflow and contract policy",
    "Security and dependencies", "Verified PR",
}


def proposal(app_id):
    return {
        "name": NAME,
        "target": "branch",
        "enforcement": "active",
        "conditions": {"ref_name": {"include": ["refs/heads/main"], "exclude": []}},
        "bypass_actors": [],
        "rules": [
            {"type": "deletion"},
            {"type": "non_fast_forward"},
            {"type": "pull_request", "parameters": {
                "required_approving_review_count": 1,
                "dismiss_stale_reviews_on_push": True,
                "require_code_owner_review": True,
                "require_last_push_approval": True,
                "required_review_thread_resolution": True,
            }},
            {"type": "required_status_checks", "parameters": {
                "required_status_checks": [
                    {"context": name, "integration_id": app_id} for name in sorted(CHECKS)
                ],
                "strict_required_status_checks_policy": True,
            }},
        ],
    }


def api(path, data=None):
    args = ["gh", "api", "--hostname", "github.com", f"repos/{REPO}/{path}"]
    if data is not None:
        args.extend(["--method", "POST", "--input", "-"])
    return json.loads(subprocess.check_output(args, input=None if data is None else json.dumps(data), text=True))


def verified_app(runs):
    by_name = {name: [] for name in CHECKS}
    for run in runs:
        if run["name"] in by_name:
            by_name[run["name"]].append(run)
    apps = set()
    for name, matches in by_name.items():
        if len(matches) != 1:
            raise ValueError(f"Missing or ambiguous check {name}")
        check = matches[0]
        if check["conclusion"] != "success" or check["app"]["slug"] != "github-actions":
            raise ValueError(f"Unverified check {name}")
        apps.add(check["app"]["id"])
    if len(apps) != 1 or not all(isinstance(app, int) and app > 0 for app in apps):
        raise ValueError("Inconsistent verification source")
    return apps.pop()


def verify(actual, expected):
    for key in ("name", "target", "enforcement", "conditions", "bypass_actors"):
        if actual.get(key) != expected[key]:
            raise ValueError(f"Ruleset differs at {key}")
    published = {r["type"]: r.get("parameters", {}) for r in actual["rules"]}
    for rule in expected["rules"]:
        kind = rule["type"]
        if kind not in published:
            raise ValueError(f"Missing rule {kind}")
        for field, value in rule.get("parameters", {}).items():
            found = published[kind].get(field)
            if field == "required_status_checks":
                found = sorted(found or [],key=lambda c:c["context"])
            if found != value:
                raise ValueError(f"Unexpected {kind} setting {field}")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    mode = parser.add_mutually_exclusive_group()
    mode.add_argument("--apply", action="store_true", help="create the ruleset if missing and verify it")
    mode.add_argument("--verify", action="store_true", help="verify live protection without writes")
    args = parser.parse_args()
    if not (args.apply or args.verify):
        print(json.dumps(proposal("resolved from the successful GitHub Actions checks"), indent=2))
        return
    sha = api("branches/main")["commit"]["sha"]
    checks = api(f"commits/{sha}/check-runs?filter=latest&per_page=100")
    if checks["total_count"] != len(checks["check_runs"]):
        raise ValueError("Check list is incomplete")
    expected = proposal(verified_app(checks["check_runs"]))
    api(f"contents/.github/CODEOWNERS?ref={sha}")
    rules = api("rulesets?per_page=100")
    matches = [rule["id"] for rule in rules if rule["name"] == NAME]
    if len(rules) >= 100 or len(matches) > 1:
        raise ValueError("Inspect the existing rulesets before proceeding")
    if not matches:
        if not args.apply:
            raise ValueError("Main ruleset is absent")
        if api("branches/main")["commit"]["sha"] != sha:
            raise ValueError("Main changed during verification")
        matches = [api("rulesets", expected)["id"]]
    verify(api(f"rulesets/{matches[0]}"), expected)
    print(f"Verified {REPO} ruleset {matches[0]} for main at {sha}")


if __name__ == "__main__":
    main()
