import unittest
import uuid
from datetime import datetime, timedelta, timezone
from unittest.mock import patch

from mirror.render_probe import BATCH_SIZE, coverage, make_task, merge, selectable, verify_local_state, verify_state
from mirror.pool import build_pool, utc_round, verify_pool
from mirror.snapshot import json_bytes, parse_json
from test_pool import source, RUN_URL


def timestamp(value):
    return value.isoformat(timespec="milliseconds").replace("+00:00", "Z")


NOW = datetime(2026, 12, 7, tzinfo=timezone.utc)
HASH = "a" * 64


def node(i, protocol="udp"):
    return {"id": f"v1:{i:064x}", "openvpn_config_sha256": HASH, "probe_reason": protocol,
            "first_seen_at": timestamp(NOW - timedelta(days=4)),
            "last_seen_at": timestamp(NOW - timedelta(days=4)), "present_in_latest_source": False}


def batch(row, instant, status, *, attempted=True, config=HASH):
    at = timestamp(instant)
    return {"schema_version": 3, "batch_id": str(uuid.uuid4()), "round": utc_round(at),
            "started_at": at, "finished_at": at, "results": [
                {"id": row["id"], "config_sha256": config, "protocol": row["probe_reason"],
                 "checked_at": at, "attempted": attempted, "status": status,
                 "stage": {"verified": "connected", "failed": "openvpn", "unknown": "warp"}[status],
                 "connect_ms": 20 if status == "verified" else None,
                 "https_ms": 456 if status == "verified" else None}]}


class RenderProbeTests(unittest.TestCase):
    def test_local_sweep_uses_its_own_state_and_only_prunes_confirmed_absent_nodes(self):
        old, current, recently_reached = (node(i) for i in range(3))
        current["present_in_latest_source"] = True
        nodes = {row["id"]: row for row in (old, current, recently_reached)}
        processed = {}
        commit = "d" * 40
        at = timestamp(NOW)

        def local_fail(row):
            result = batch(row, NOW, "failed")
            result.update(probe_source="local_warp", sweep_commit=commit)
            result["results"][0].update(attempts=10, successes=0, confirmed_failures=2, last_success_at=None,
                                       first_confirmed_failure_at=timestamp(NOW - timedelta(hours=7)),
                                       last_confirmed_failure_at=at)
            return result

        rejected = merge(nodes, [local_fail(old)], processed, at, False, "c" * 40)
        self.assertEqual(rejected["render_batches_invalid"], 1)
        self.assertIn(old["id"], nodes)
        render = batch(recently_reached, NOW - timedelta(hours=1), "verified")
        result = merge(nodes, [local_fail(old), local_fail(current), local_fail(recently_reached), render],
                       processed, at, False, commit)
        self.assertEqual(result["local_sweep_pruned"], 1)
        self.assertEqual(result["local_sweep_batches_applied"], 3)
        self.assertEqual(result["render_batches_applied"], 1)
        self.assertIn(current["id"], nodes)
        self.assertIn(recently_reached["id"], nodes)
        self.assertEqual(coverage(nodes.values(), at)["attempted_12h"], 1)
        verify_local_state(current, at)

    def test_udp_silence_can_confirm_a_local_failure_after_ten_attempts(self):
        udp, tcp = node(0), node(1, "tcp")
        udp["present_in_latest_source"] = True
        nodes, processed = {row["id"]: row for row in (udp, tcp)}, {}
        commit = "d" * 40
        at = timestamp(NOW)

        def silence(row, attempts):
            fragment = batch(row, NOW, "failed")
            fragment.update(probe_source="local_warp", sweep_commit=commit)
            fragment["results"][0].update(attempts=attempts, successes=0, confirmed_failures=1, udp_no_responses=1,
                                          last_success_at=None, first_confirmed_failure_at=at, last_confirmed_failure_at=at)
            return fragment

        result = merge(nodes, [silence(udp, 9), silence(udp, 10), silence(tcp, 10)], processed, at, False, commit)
        self.assertEqual(result["local_sweep_batches_applied"], 1)
        self.assertEqual(result["render_batches_invalid"], 2)
        self.assertEqual(udp["local_vpn_probe"]["status"], "failed")
        self.assertEqual(udp["local_vpn_probe"]["udp_no_responses"], 1)
        verify_local_state(udp, at)

    def test_pool_publication_includes_verifiable_task_and_current_results(self):
        at = timestamp(NOW)
        original = build_pool(source(), at)
        task = parse_json(original.files["pool/render-task.json"])
        self.assertEqual(len(task["targets"]), 2)
        catalog = parse_json(original.files["pool/servers.json"])
        row = catalog["servers"][0]
        next_time = NOW + timedelta(minutes=30)
        result = batch(row, next_time, "verified", config=row["openvpn_config_sha256"])
        local = batch(row, next_time, "verified", config=row["openvpn_config_sha256"])
        local.update(probe_source="local_warp", sweep_commit="a" * 40)
        local["results"][0].update(attempts=10, successes=3, confirmed_failures=0,
                                   last_success_at=timestamp(next_time))
        updated = build_pool(source(), timestamp(next_time), previous=original.files,
                             batches=[result, local], local_sweep=local["sweep_commit"])
        published = parse_json(updated.files["pool/servers.json"])["servers"][0]
        self.assertEqual(published["tcp_probe"], row["tcp_probe"])
        self.assertEqual(published["vpn_probe"]["https_ms"], 456)
        self.assertEqual(published["local_vpn_probe"]["successes"], 3)
        index = updated.index("a" * 40, timestamp(next_time), timestamp(next_time), RUN_URL)
        self.assertEqual(updated.report["vpn_coverage"]["verified"], 1)
        verify_pool(index, updated.files)

    def test_published_task_remains_verifiable_after_planner_priority_changes(self):
        at = timestamp(NOW)
        published = build_pool(source(), at)
        index = published.index("a" * 40, at, at, RUN_URL)

        def change_order(rows, fetched_at):
            task = parse_json(make_task(rows, fetched_at))
            task["targets"].reverse()
            return json_bytes(task)

        with patch("mirror.render_probe.make_task", change_order):
            verify_pool(index, published.files)

    def test_control_selection_prioritizes_recent_successes_and_unique_addresses(self):
        candidates = [node(i) for i in range(4)]
        for i, row in enumerate(candidates):
            row.update(ip="8.8.8.8" if i in (1, 2) else f"1.1.1.{i + 1}", config={})
            row["vpn_probe"] = {"config_sha256": HASH, "status": "verified",
                                "last_success_at": timestamp(NOW - timedelta(minutes=[90, 20, 5, 30][i]))}
        task = parse_json(make_task(candidates, timestamp(NOW)))
        self.assertEqual([row["id"] for row in task["controls"]], [candidates[2]["id"], candidates[3]["id"]])

    def test_rolling_window_covers_5000_after_a_missed_batch(self):
        nodes = {r["id"]: r for r in (node(i, ("tcp", "udp")[i % 2]) for i in range(5000))}
        for slot in range(96):
            now = NOW + timedelta(minutes=30 * slot)
            work = selectable(nodes.values(), now)
            self.assertLessEqual(len(work), BATCH_SIZE)
            if slot != 9:
                for row in work:
                    row["vpn_probe"] = {"config_sha256": HASH, "attempted_at": timestamp(now), "status": "verified"}
            if slot >= 23:
                self.assertEqual(coverage(nodes.values(), timestamp(now))["attempted_12h"], 5000)

    def test_provisional_progress_and_final_failure_are_idempotent(self):
        row = node(0)
        nodes, processed = {row["id"]: row}, {}
        for round_id in range(3):
            at = NOW + timedelta(hours=12 * round_id)
            first = batch(row, at, "unknown")
            merge(nodes, [first], processed, timestamp(at), True)
            self.assertIn(row["id"], nodes)
            final = batch(row, at, "failed")
            merge(nodes, [final, final], processed, timestamp(at), True)
            if round_id < 2:
                self.assertEqual(row["vpn_probe"]["consecutive_failures"], round_id + 1)
                verify_state(row, timestamp(at))
        self.assertEqual(nodes, {})

    def test_config_mismatch_and_guarded_attempt_do_not_delete(self):
        row = node(0)
        nodes, processed = {row["id"]: row}, {}
        for round_id in range(4):
            at = NOW + timedelta(hours=12 * round_id)
            merge(nodes, [batch(row, at, "failed", config="b" * 64),
                          batch(row, at, "unknown", attempted=False)], processed, timestamp(at), True)
        self.assertEqual(row["vpn_probe"]["consecutive_failures"], 0)
        self.assertEqual(coverage(nodes.values(), timestamp(at))["attempted_12h"], 0)

    def test_late_success_wins_in_same_round(self):
        row = node(0)
        nodes, processed = {row["id"]: row}, {}
        late = NOW + timedelta(minutes=30)
        merge(nodes, [batch(row, late, "failed")], processed, timestamp(late), False)
        merge(nodes, [batch(row, NOW, "verified")], processed, timestamp(late), False)
        self.assertEqual(row["vpn_probe"]["status"], "verified")
        self.assertEqual(row["vpn_probe"]["attempted_at"], timestamp(late))
        self.assertEqual(row["vpn_probe"]["consecutive_failures"], 0)
