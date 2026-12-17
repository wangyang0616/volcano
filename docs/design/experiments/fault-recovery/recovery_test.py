"""Executable design examples. No Kubernetes controller or training code is run."""
from dataclasses import dataclass
from typing import Optional
import unittest


@dataclass(frozen=True)
class Recovery:
    scope: str
    pod_group_uid: str
    targets: tuple = ()
    started_at: Optional[int] = None


class Job:
    max_retry = 3

    def __init__(self, allowed=(), first="Pod"):
        self.allowed = allowed
        self.first = first
        self.rv, self.version, self.retry = 1, 7, 0
        self.group, self.active = "pg-a", None
        self.pods = {i: f"old-{i}" for i in range(8)}

    def key(self):
        return ("job-u", self.version, self.retry)

    def submit(self, rv, now, sources, fallback=None, *, local_applicable=True):
        if rv != self.rv or self.retry >= self.max_retry - 1:
            return False
        if (not sources and fallback != "Timeout") or any(self.pods.get(i) != uid for i, uid in sources):
            return False
        targets = tuple(sorted(set(sources)))
        if self.active:
            if self.active.scope != "Pod" or fallback not in ("Failure", "Timeout"):
                return False
            if fallback == "Timeout" and (self.active.started_at is None or now < self.active.started_at + 120):
                return False
            if fallback == "Failure" and set(targets) <= set(self.active.targets):
                return False
        elif fallback:
            return False
        elif self.first == "Pod" and (not local_applicable or (self.allowed and self.retry == self.max_retry - 2)):
            fallback = "NotApplicable"
        if fallback and fallback not in self.allowed:
            return False
        # A single status compare-and-swap, including the version on Job entry.
        if self.first == "Job" or fallback:
            self.active = Recovery("Job", self.group)
            self.version += 1
        else:
            self.active = Recovery("Pod", self.group, targets, now if "Timeout" in self.allowed else None)
        self.retry += 1
        self.rv += 1
        return True

    def replace(self, key, i, old_uid, new_uid):
        if not self.active or self.active.scope != "Pod" or self.key() != key:
            return False
        if (i, old_uid) not in self.active.targets or self.pods.get(i) != old_uid:
            return False
        self.pods[i] = new_uid
        return True

    def finish(self, key, *, requirements_met, allocation_conflict=False):
        # The caller checks membership, current allocation identity and any required notification.
        if not self.active or self.key() != key or not requirements_met or allocation_conflict:
            return False
        if self.active.scope == "Pod":
            if self.group != self.active.pod_group_uid:
                return False
            if any(self.pods.get(i) in (None, uid) for i, uid in self.active.targets):
                return False
        elif self.group == self.active.pod_group_uid:
            return False
        self.active = None
        self.rv += 1
        return True


class Reset:
    def __init__(self):
        self.rv, self.count, self.marker = 1, 0, None

    def update(self, job, key, rv, scheduled=True, *, allocation_conflict=False):
        if not job.active or key != job.key() or not scheduled or allocation_conflict:
            return False
        if self.marker == key:
            return True
        if rv != self.rv:
            return False
        self.count = self.count + 1 if job.active.scope == "Pod" else 0
        self.marker = key
        self.rv += 1
        return True


class RecoveryExamples(unittest.TestCase):
    def setUp(self):
        self.j, self.cm = Job(), Reset()
        self.a = [(3, "old-3")]

    def test_same_card_without_clear(self):
        # A one-way source supplies immutable event IDs and occurrence times.
        # No clear message is generated. Both bindings use the same card.
        def sources(job, binding, event, previous_id=None):
            uid, device, bound_at = binding
            event_id, failed_device, occurred_at = event
            if event_id == previous_id or job.pods[3] != uid:
                return []
            if device == failed_device and bound_at < occurred_at:
                return [(3, uid)]
            return []

        for scope in ("Pod", "Job"):
            with self.subTest(scope=scope):
                j, cm = Job(first=scope), Reset()
                a, b = ("old-3", "card-3", 10), ("B", "card-3", 30)
                original = ("F1", "card-3", 20)
                self.assertTrue(j.submit(j.rv, 21, sources(j, a, original)))
                key = j.key()
                if scope == "Pod":
                    self.assertTrue(j.replace(key, 3, "old-3", "B"))
                else:
                    j.group = "pg-b"
                    j.pods = {i: f"new-{i}" for i in range(8)}
                    j.pods[3] = "B"
                self.assertEqual(sources(j, b, original), [])
                self.assertEqual(sources(j, b, ("F1", "card-3", 40), previous_id="F1"), [])
                self.assertFalse(j.finish(key, requirements_met=j.pods[3] == a[0]))
                if scope == "Pod":
                    self.assertTrue(cm.update(j, key, cm.rv))
                    self.assertTrue(cm.update(j, key, cm.rv))
                self.assertTrue(j.finish(key, requirements_met=j.pods[3] == b[0]))
                self.assertFalse(j.submit(j.rv, 500, sources(j, b, original)))
                self.assertEqual((j.retry, cm.count), (1, 1 if scope == "Pod" else 0))
                new = sources(j, b, ("F2", "card-3", 509), previous_id="F1")
                self.assertTrue(j.submit(j.rv, 510, new))

    def test_current_isolation_conflict(self):
        for sent in (False, True):
            with self.subTest(already_notified=sent):
                j, cm = Job(), Reset()
                self.assertTrue(j.submit(j.rv, 0, self.a))
                key = j.key()
                self.assertTrue(j.replace(key, 3, "old-3", "B"))
                if sent:
                    self.assertTrue(cm.update(j, key, cm.rv))
                # The enforcing source still forbids this allocation, even if
                # the original fault has disappeared from the aggregate.
                self.assertFalse(cm.update(j, key, cm.rv, allocation_conflict=True))
                self.assertFalse(j.finish(key, requirements_met=True, allocation_conflict=True))
                self.assertEqual((cm.count, j.retry, j.pods[3]), (int(sent), 1, "B"))
                self.assertTrue(cm.update(j, key, cm.rv, allocation_conflict=False))
                self.assertTrue(j.finish(key, requirements_met=cm.marker == key))
                self.assertEqual((cm.count, j.retry), (1, 1))

    def test_duplicate_sources_and_two_workers(self):
        j = self.j
        sources = self.a * 2 + [(6, "old-6")]
        self.assertTrue(j.submit(1, 0, sources))
        self.assertFalse(j.submit(1, 1, sources))
        self.assertFalse(j.submit(j.rv, 2, sources))
        self.assertEqual((j.retry, len(j.active.targets)), (1, 2))
        self.assertIsNone(j.active.started_at)

    def test_same_name_and_lost_responses(self):
        j, cm = self.j, self.cm
        j.submit(1, 0, self.a)
        key = j.key()
        self.assertTrue(j.replace(key, 3, "old-3", "B"))
        self.assertFalse(j.replace(key, 3, "old-3", "C"))
        self.assertFalse(j.finish(key, requirements_met=cm.marker == key))
        self.assertTrue(cm.update(j, key, 1))
        self.assertTrue(cm.update(j, key, cm.rv))
        self.assertEqual((cm.rv, cm.count), (2, 1))
        self.assertTrue(j.finish(key, requirements_met=cm.marker == key))
        self.assertFalse(j.submit(j.rv, 3, self.a))
        self.assertTrue(j.submit(j.rv, 4, [(3, "B")]))
        self.assertFalse(cm.update(j, key, cm.rv))
        self.assertFalse(cm.update(j, j.key(), 1))
        self.assertTrue(j.replace(j.key(), 3, "B", "C"))
        self.assertTrue(cm.update(j, j.key(), cm.rv))
        self.assertEqual((j.retry, cm.count), (2, 2))

    def test_new_member_before_completion(self):
        other = [(6, "old-6")]
        limited = Job(("Timeout",))
        limited.submit(1, 0, self.a)
        self.assertFalse(limited.submit(limited.rv, 10, other, "Failure"))
        j = Job(("Failure",))
        j.submit(1, 0, self.a)
        key = j.key()
        self.assertTrue(j.submit(j.rv, 11, other, "Failure"))
        self.assertEqual(j.active, Recovery("Job", "pg-a"))
        self.assertFalse(j.submit(j.rv, 12, other, "Failure"))
        self.assertFalse(j.replace(key, 3, "old-3", "B"))
        self.assertFalse(self.cm.update(j, key, self.cm.rv))
        self.assertEqual((j.retry, j.version, j.active.scope), (2, 8, "Job"))

    def test_pending_does_not_create_a_new_action(self):
        j, cm = self.j, self.cm
        j.submit(1, 0, self.a)
        key = j.key()
        self.assertFalse(cm.update(j, key, 1, scheduled=False))
        self.assertFalse(j.submit(j.rv, 125, self.a, "Timeout"))
        self.assertEqual(j.key(), key)
        self.assertTrue(j.replace(key, 3, "old-3", "B"))
        self.assertTrue(cm.update(j, key, 1))
        self.assertTrue(j.finish(key, requirements_met=cm.marker == key))

    def test_timeout_and_retry_budget(self):
        missing = Job(("Timeout",))
        self.assertTrue(missing.submit(1, 0, self.a))
        missing.active = Recovery("Pod", missing.group, missing.active.targets)
        self.assertFalse(missing.submit(missing.rv, 121, [], "Timeout"))
        self.assertEqual((missing.retry, missing.version), (1, 7))

        j = Job(("Timeout",))
        j.submit(1, 0, self.a)
        self.assertEqual(j.active.started_at, 0)
        del j.pods[3]
        self.assertFalse(j.submit(j.rv, 119, [], "Timeout"))
        self.assertTrue(j.submit(j.rv, 120, [], "Timeout"))
        self.assertEqual(j.active, Recovery("Job", "pg-a"))
        self.assertEqual((j.retry, j.version), (2, 8))

    def test_last_retry_respects_scope(self):
        limited = Job(("Failure",))
        limited.retry = 1
        self.assertFalse(limited.submit(limited.rv, 0, self.a))
        j = Job(("NotApplicable",))
        j.retry = 1
        self.assertTrue(j.submit(j.rv, 0, self.a))
        self.assertEqual((j.active.scope, j.retry), ("Job", 2))

    def test_rank_zero_skips_pod_step(self):
        j = Job(("NotApplicable",))
        self.assertTrue(j.submit(1, 0, [(0, "old-0")], local_applicable=False))
        self.assertEqual((j.retry, j.version, j.active.scope), (1, 8, "Job"))

    def test_job_only_without_runtime_notification(self):
        j = Job(first="Job")
        self.assertTrue(j.submit(j.rv, 0, self.a))
        self.assertEqual(j.active, Recovery("Job", "pg-a"))
        self.assertFalse(j.replace(j.key(), 3, "old-3", "B"))
        self.assertFalse(j.finish(j.key(), requirements_met=True))  # old group
        j.group = "pg-b"
        j.pods = {i: f"new-{i}" for i in range(8)}
        self.assertTrue(j.finish(j.key(), requirements_met=True))
        self.assertEqual((j.version, j.retry), (8, 1))

    def test_other_vendor_can_replace_zero_without_reset(self):
        # Synthetic peer workers have no special rank and no notification object.
        for fail in (False, True):
            j = Job(("Failure",))
            self.assertTrue(j.submit(j.rv, 0, [(0, "old-0")], local_applicable=True))
            first = j.key()
            self.assertTrue(j.replace(first, 0, "old-0", "B"))
            if fail:
                self.assertTrue(j.submit(j.rv, 1, [(0, "B")], "Failure"))
                self.assertFalse(j.finish(first, requirements_met=True))
                j.group = "pg-b"
                j.pods = {i: f"new-{i}" for i in range(8)}
            self.assertTrue(j.finish(j.key(), requirements_met=True))
            self.assertEqual((j.version, j.retry), (8, 2) if fail else (7, 1))


if __name__ == "__main__":
    unittest.main(verbosity=2)
