"""Offline check of a1.py's condition timing: python3 test/load/test_a1.py"""
import os
import sys
import unittest

sys.path.insert(0, os.path.dirname(__file__))
import a1  # noqa: E402


def cr(phase=None, **conds):
    return {"metadata": {"name": "o-a01"},
            "status": {"phase": phase, "conditions": [{"type": t, "status": s} for t, s in conds.items()]}}


class ConditionTiming(unittest.TestCase):
    def test_last_true_before_ready_counts(self):
        t, it = a1.Tracker(), a1.Item(1, "o-a01")
        t.expect(it)
        t.on_event("ADDED", cr(ProxyAccessReady="True", ComputeReady="True"), 1.0)  # NoNamespace: True early
        t.on_event("MODIFIED", cr(ProxyAccessReady="False", ComputeReady="True"), 2.0)
        t.on_event("MODIFIED", cr(ProxyAccessReady="True", ComputeReady="True"), 5.0)
        t.on_event("MODIFIED", cr("Ready", ProxyAccessReady="True", ComputeReady="True"), 6.0)
        self.assertEqual(it.cond, {"ProxyAccessReady": 5.0, "ComputeReady": 1.0})
        self.assertEqual(it.added, 1.0)
        self.assertEqual(it.ready, 6.0)

    def test_frozen_after_ready_and_other_crs_ignored(self):
        t, it = a1.Tracker(), a1.Item(1, "o-a01")
        t.expect(it)
        t.on_event("MODIFIED", cr("Ready", NetworkReady="True"), 3.0)
        t.on_event("MODIFIED", cr("Ready", NetworkReady="False"), 4.0)
        t.on_event("MODIFIED", cr("Ready", NetworkReady="True"), 5.0)
        t.on_event("MODIFIED", {"metadata": {"name": "other"}, "status": {"phase": "Ready"}}, 6.0)
        t.on_event("DELETED", cr(), 9.0)
        self.assertEqual((it.cond, it.ready, it.gone), ({"NetworkReady": 3.0}, 3.0, 9.0))
        row = dict(zip(a1.COLUMNS, a1.row(it)))
        self.assertEqual(row["ready_ms"], "")  # sent unset: no time without its start


if __name__ == "__main__":
    unittest.main()
