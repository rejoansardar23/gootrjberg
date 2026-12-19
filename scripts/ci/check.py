"""Fail closed on missing checks, execution gaps, contract breaks and test erosion."""
import json
import os
import pathlib
import re
import subprocess
import sys
from collections import Counter, defaultdict

Path = pathlib.Path
JOBS = {"build","docker","lint","lint-prettier","test-unit","policy","security"}
TEST = re.compile(r"(?m)^func\s+((?:Test|Fuzz|Benchmark)\w*)\s*\(")
SCENARIO = re.compile(r"(?m)^\s*Scenario(?: Outline)?:\s*([^\n]+)")
ASSERTION = re.compile(r"\.(?:Fatalf?|Errorf?|FailNow|Fail)\s*\(|(?:assert|require)\.\w+\(")
SUPPRESS = re.compile(r"\.(?:Skip|SkipNow|Skipf)\s*\(|(?:^|\s)@(?:skip|ignore|wip)\b|//go:build.*\bignore\b")
UNFINISHED = re.compile(r"(?i)panic\(\s*[\"\x60](?:not implemented|todo)|//\s*(?:todo|fixme|stub)\b|http\.StatusNotImplemented\b")


def require(ok, msg):
    if not ok:
        raise ValueError(msg)


def git(*args):
    return subprocess.check_output(["git", *args], text=True)


def aggregate(needs):
    require(set(needs) == JOBS, f"required jobs differ: {sorted(needs)}")
    for job, info in needs.items():
        require(info.get("result") == "success", f"{job} did not succeed")


# Match roadmap packages to their actual API and executable regressions.
# A directory, coverage percentage or unrelated contract is not evidence.
FEATURES = {
    "chromium": ("chromium-pdf-a-2b", "TestRenderDeadlineFallback TestService_AuthRBACAndCrossTenantIDOR TestSLA_ControlOperationLatencyAndThroughput TestRetryStillEnforcesIdentityAndCanonicalPayload TestSummaryResourcesKeepJobsSeparate"),
    "libreoffice": ("libreoffice-office-to-pdf", "TestMergeOrderOnCacheHit TestFallbackPDFContentAndConformance TestCrossTenantIDORIsolation TestBatchTurnaroundP95SLA TestConverterDeadlineLeavesTimeForSummary TestFallbackRespectsCancelledCaller TestFallbackRetainsDocumentOrderAndLongNames TestFailedStartupReservesImmediateFallback"),
    "signed": ("signed-webhook-pipelines", "TestWebhookIntermediateChecksum TestInitialSyncBeforeLiveEvents TestCrossTenantIDORAllEndpoints TestSLA_50ConcurrentWebSocketSessions TestReplayBoundToDeliveryAcrossRestart TestStateStoreRejectsRollbackAndPersistsReceiptAtomically"),
    "pdf-ua": ("pdf-ua-accessibility", "TestUnverifiableSourceSpan TestHTTPService_CrossTenantIDOR TestSLA_SchemaComplianceAndLatencyBudgets TestOnlyValidProviderResponsesCountAsHybrid TestRequestedRouterMissing TestCommittedResultEndsProgressStream TestHTTPService_EndToEnd_ClientIDORAndSSE"),
    "template": ("template-merge-engine", "TestTemplateReservationRollback TestTemplateMergeAuditResult TestTemplateArtifactWriteFailureKeepsPendingState TestCrossTenantIDORIsolation TestSLALatencyBudgets TestRejectedMergeDoesNotPoisonRetry TestFailedMergeReplayPreserves503 TestTemplateArtifactSubstitutionAcrossRestart"),
    "worker": ("worker-pool-isolation", "TestQuerySortBudget TestBoundedRankingMatchesFullRanking TestFlightTicketAndTenantIsolation TestQueryRechecksEntitlementBeforeRanking TestSpillLifecycle TestIndexIDExhaustion"),
    "grpc": ("grpc-streaming", "TestRetryFullQueue TestEndToEndHTTPAuthIDORAndAll7Routes TestHighThroughputSchedulerSLA TestDistinctNumericOrders TestPermanentFailureReplay TestRetryEventContinuity TestUncommittedDeliveryIsNotSuccess"),
}


def require_feature_tests(expected, seen):
    for package in expected:
        if "/core/" not in package:
            continue
        name = package.rsplit("/",1)[-1]
        if name in FEATURES:
            for test in FEATURES[name][1].split():
                require((package,test) in seen, f"missing execution of {package}.{test}")


def validate_unit(lines, expected):
    seen, finished = set(), set()
    for line in lines:
        row = json.loads(line)
        pkg, name = row.get("Package",""), row.get("Test","")
        action = row.get("Action")
        if action == "output":
            print(row.get("Output",""), end="")
        require(action != "fail", f"{pkg} {name} failed")
        if action == "skip":
            require(not name and pkg not in expected, f"unexpected skip: {pkg}/{name}")
        if action == "pass":
            if name:
                seen.add((pkg, name))
            else:
                finished.add(pkg)
    require(seen and expected and expected <= finished, f"missing packages: {expected - finished}")
    require(expected <= {p for p,_ in seen}, "at least one test package ran zero tests")
    require_feature_tests(expected,seen)
    print(f"Passed {len(seen)} tests and subtests in {len(finished)} packages")


def coverage(lines, expected):
    totals = defaultdict(int)
    hits = defaultdict(int)
    for line in lines:
        if line.startswith("mode:"):
            continue
        location, statements, count = line.rsplit(None,2)
        package = location.rsplit("/",1)[0]
        totals[package] += int(statements)
        if int(count):
            hits[package] += int(statements)
    for package in sorted(expected):
        require(totals[package] > 0, f"{package} missing coverage")
        pct = 100 * hits[package] / totals[package]
        print(f"{package} {pct:.2f}%")
        require(pct >= 85, f"{package} below 85% statement coverage")


def compare_test(path, before, after):
    if path.endswith("_test.go"):
        require(not (Counter(TEST.findall(before)) - Counter(TEST.findall(after))), f"{path}: test removed or renamed")
        def counts(code):
            parts = TEST.split(code)
            return {name: len(ASSERTION.findall(body)) for name,body in zip(parts[1::2],parts[2::2])}
        prior = counts(before)
        for name,n in counts(after).items():
            require(n >= prior.get(name,0), f"{path}: fewer direct assertions in {name}")
            if name not in prior:
                body = TEST.split(after)
                block = body[body.index(name)+1].rsplit("}",1)[0].strip()
                require("{" in block and block.split("{",1)[1].strip() not in ("","return"),f"{path}: empty {name}")
    if path.endswith(".feature"):
        require(not (Counter(SCENARIO.findall(before)) - Counter(SCENARIO.findall(after))),f"{path}: missing scenarios")
        require(len(re.findall(r"(?m)^\s*Then ",after)) >= len(re.findall(r"(?m)^\s*Then ",before)), f"{path}: lost expectations")


def compare_api(old, new):
    for path, methods in old["paths"].items():
        require(path in new["paths"], f"removed API path {path}")
        for verb, operation in methods.items():
            if verb not in {"get","post","put","delete","patch","options","head","trace"}:
                continue
            current = new["paths"][path].get(verb)
            require(current, f"removed {verb} {path}")
            require(set(operation["responses"]) <= set(current["responses"]), f"removed response from {path}")
            if operation.get("security",old.get("security")):
                require(current.get("security",new.get("security")), f"removed security from {path}")
    for key,schema in old.get("components",{}).get("schemas",{}).items():
        candidate = new.get("components",{}).get("schemas",{}).get(key)
        require(candidate is not None, f"removed schema {key}")
        for name,prop in schema.get("properties",{}).items():
            target = candidate.get("properties",{}).get(name)
            require(target is not None and target.get("type")==prop.get("type"),f"removed or retyped {key}.{name}")


def local_refs(value):
    if isinstance(value,dict):
        for key, item in value.items():
            if key in {"$ref","$dynamicRef"}:
                require(isinstance(item,str) and item.startswith("#/"),"only bundled local schema references are accepted")
            local_refs(item)
    elif isinstance(value,list):
        for item in value:
            local_refs(item)


def check_workflow(workflow):
    jobs = workflow["jobs"]
    triggers = workflow["on"]
    require("pull_request" in triggers and "merge_group" in triggers, "missing PR or queue trigger")
    trigger = triggers["pull_request"] or {}
    require(trigger.get("branches",["main"]) == ["main"] and
            not (set(trigger) & {"paths","paths-ignore","branches-ignore","types"}), "restricted PR trigger")
    require(set(jobs["verified"]["needs"]) == JOBS, "incorrect job dependencies")
    require("always()" in jobs["verified"].get("if",""), "aggregate must run on failure")
    commands = {
        "test-unit":"make verify-unit","build":"make verify-build","docker":"make verify-integration",
        "policy":"make verify-policy","security":"make verify-security","lint":"make lint",
        "lint-prettier":"make lint-prettier",
    }
    for name in JOBS | {"verified"}:
        job = jobs[name]
        require("continue-on-error" not in job, f"{name}: suppressed job failure")
        require("if" not in job or name=="verified", f"{name}: conditional gate")
        if name in commands:
            require(any(step.get("run","").strip()==commands[name] for step in job["steps"]), f"{name}: missing command")
        for step in job["steps"]:
            require("if" not in step, f"{name}: conditional step")
            require("continue-on-error" not in step and "|| true" not in step.get("run",""),f"{name}: suppressed failure")
            if "uses" in step:
                require(re.search("@[0-9a-f]{40}$",step["uses"]),f"{name}: unpinned action")


def load_unique_yaml(raw, *, workflow=False):
    """Reject shadowed response codes or jobs before conversion to a dict."""
    import yaml

    # Preserve literal workflow keys such as 'on'. Use typed values for OpenAPI.
    base = yaml.BaseLoader if workflow else yaml.SafeLoader

    class UniqueLoader(base):
        def construct_mapping(self, node, deep=False):
            seen = set()
            for key_node, _ in node.value:
                key = self.construct_object(key_node, deep=False)
                require(isinstance(key, (str, int, float, bool, type(None))),
                        f"invalid YAML key at line {key_node.start_mark.line + 1}")
                require(key not in seen,
                        f"duplicate YAML key {key!r} at line {key_node.start_mark.line + 1}")
                seen.add(key)
            return super().construct_mapping(node, deep=deep)

    return yaml.load(raw, Loader=UniqueLoader)


def policy(base):
    import yaml
    from openapi_spec_validator import validate
    require(re.fullmatch("[0-9a-f]{40}",base), "expected full base SHA")
    git("cat-file","-e",base+"^{commit}")
    changed = git("diff","--no-renames","--name-only","-z",base,"HEAD").strip("\0").split("\0")
    names = set(git("ls-tree","-r","--name-only","-z",base).split("\0"))
    for path in filter(None,changed):
        if path.startswith("vendor/"):
            continue
        if path.endswith((".go",".feature")):
            old = git("show",base+":"+path) if path in names else ""
            new = Path(path).read_text() if Path(path).is_file() else ""
            compare_test(path,old,new)
            for line in git("diff","--no-renames","-U0",base,"HEAD","--",path).splitlines():
                if line.startswith("+") and not line.startswith("+++"):
                    require(not SUPPRESS.search(line), f"{path}: new test suppression")
                    if path.endswith(".go") and not path.endswith("_test.go"):
                        require(not UNFINISHED.search(line), f"{path}: incomplete production code")
        if path.startswith("contracts/") and path.endswith((".yaml",".yml",".json")) and path in names:
            require(Path(path).is_file(),f"removed contract {path}")
        if path.startswith("core/") and path.endswith(".go") and not path.endswith("_test.go"):
            package = Path(path).parent
            require(any(Path(p).parent==package and p.endswith("_test.go") for p in changed),f"{package}: missing regression test change")
    migrations = [p for p in changed if ("/migrations/" in "/"+p or p.endswith(".sql"))]
    require(not migrations, "a database change needs a reviewed engine-specific up/down/up CI gate before merge")
    routes = set()
    for p in sorted(Path("contracts").glob("*.y*ml")):
        doc = load_unique_yaml(p.read_text())
        require(doc.get("openapi") and doc.get("paths"), f"empty contract {p}")
        local_refs(doc)
        validate(doc)
        routes.update(path for path,ops in doc["paths"].items() if "post" in ops)
        if str(p) in names:
            compare_api(yaml.safe_load(git("show",base+":"+str(p))),doc)
        print(f"Validated {p} with {len(doc['paths'])} routes")
    for pkg in Path("core").glob("*"):
        if pkg.is_dir() and any(pkg.glob("*.go")):
            require(any(pkg.glob("*_test.go")), f"{pkg}: no tests")
            require(any(Path("contracts").glob("*.yaml")), f"{pkg}: contract missing")
            if pkg.name in FEATURES:
                route = FEATURES[pkg.name][0]
                require("/api/v2/gootrjberg/" + route in routes, f"missing POST contract for {pkg}")
                scenario = Path("test/integration/features") / (route.replace("-","_") + "_v2.feature")
                require(scenario.is_file() and "cross-tenant" in scenario.read_text().lower(), f"missing isolation scenario for {pkg}")
    for name in ["docs/TESTING.md","AGENTS.md","CONTRIBUTING.md",".github/pull_request_template.md",".github/CODEOWNERS"]:
        require(Path(name).is_file(), f"missing {name}")
    workflow = load_unique_yaml(Path(".github/workflows/continuous-integration.yml").read_text(), workflow=True)
    check_workflow(workflow)
    print("Source and workflow policy passed")


if __name__ == "__main__":
    mode = sys.argv[1]
    if mode == "policy":
        policy(sys.argv[2])
    elif mode == "aggregate":
        aggregate(json.loads(os.environ["JOB_RESULTS"]))
    elif mode in {"unit","coverage"}:
        packages = set(Path(sys.argv[2]).read_text().splitlines())
        (validate_unit if mode=="unit" else coverage)(sys.stdin,packages)
    else:
        raise SystemExit("unknown check")
