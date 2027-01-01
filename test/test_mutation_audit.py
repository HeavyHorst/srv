import json
import re
import subprocess
import unittest

from mutation_audit import MUTANTS, ROOT, check_result


class MutationAuditTest(unittest.TestCase):
    def test_mutation_anchors_exist(self):
        for mutant in MUTANTS:
            with self.subTest(name=mutant["name"]):
                source = (ROOT / mutant["file"]).read_text()
                self.assertIn(mutant["old"], source)
                self.assertNotEqual(mutant["old"], mutant["new"])

    def test_pool_model_distinguishes_charge_failures(self):
        cases = {
            "pool-lost-replica": "lost pool promise: got 0 want 155189248",
            "pool-duplicate-replica": "duplicate pool promise: got 486539264 want 243269632",
            "pool-ignore-foreign-lv": "wrong thin rewrite charge: got 0 want 4259840",
            "pool-unconfirmed-allocation": "unproven pool charge after first-created: <nil>",
        }
        for name, failure in cases.items():
            with self.subTest(name=name):
                matches = [m["name"] for m in MUTANTS if m["test"] == "TestPoolStateMachine"
                           and re.fullmatch(m["assertion"], failure)]
                self.assertEqual(matches, [name])

    def check(self, events, baseline=False, code=None, stderr=""):
        output = "\n".join(json.dumps({"Package": "srv/p", "Action": action, "Test": name,
                                      "Output": message}) for action, name, message in events)
        if code is None:
            code = 0 if baseline else 1
        result = subprocess.CompletedProcess([], code, output, stderr)
        return check_result(result, "./p", "TestGuard/tap", None if baseline else "invalid proof committed")

    start = [("start", None, ""), ("run", "TestGuard", ""), ("run", "TestGuard/tap", "")]
    passed = [("pass", name, "") for name in ("TestGuard/tap", "TestGuard", None)]
    failed = [("fail", name, "") for name in ("TestGuard/tap", "TestGuard", None)]
    assertion = ("output", "TestGuard/tap", "    cleanup_test.go:183: invalid proof committed\n")

    def test_baseline_requires_executed_leaf(self):
        self.assertIsNone(self.check(self.start + self.passed, baseline=True))
        self.assertIsNotNone(self.check(self.start[:-1] + self.passed[1:], baseline=True))
        skipped = [("skip", "TestGuard/tap", "")] + self.passed[1:]
        self.assertIsNotNone(self.check(self.start + skipped, baseline=True))

    def test_hegel_requires_failure_not_trace(self):
        trace = ("output", "TestGuard/tap", "Draw 1: invalid proof committed\n")
        self.assertIsNotNone(self.check(self.start + [trace] + self.failed))
        for prefix in ("failure", "failure in worker 2"):
            failure = ("output", "TestGuard/tap", f"{prefix}: invalid proof committed\n")
            self.assertIsNone(self.check(self.start + [trace, failure] + self.failed))
            unrelated = ("output", "TestGuard/tap", "failure in worker 1: store unavailable\n")
            self.assertIsNotNone(self.check(self.start + [failure, unrelated] + self.failed))

    def test_failure_requires_only_the_target_assertion(self):
        self.assertIsNone(self.check(self.start + [self.assertion] + self.failed))
        unrelated = ("output", "TestGuard/tap", "cleanup_test.go:42: database unavailable")
        for outputs in ([], [unrelated], [self.assertion, unrelated],
                        [self.assertion, ("output", "TestGuard/tap", "helper.go:42: cleanup failed")],
                        [("output", "TestGuard", self.assertion[2])],
                        [("output", "TestGuard/other", self.assertion[2])]):
            with self.subTest(outputs=outputs):
                self.assertIsNotNone(self.check(self.start + outputs + self.failed))

    def test_abnormal_exit_overrides_matching_assertion(self):
        events = self.start + [self.assertion] + self.failed
        for reason in ("panic: unexpected", "fatal error: deadlock", "signal: killed",
                       "test timed out", "build failed", "setup failed"):
            with self.subTest(reason=reason):
                self.assertIsNotNone(self.check(events + [("output", None, reason)]))
        self.assertIsNotNone(self.check(events[:-1]))
        self.assertIsNotNone(self.check(events, stderr="go: failed"))
        for code in (0, -9, 2):
            self.assertIsNotNone(self.check(events, code=code))
