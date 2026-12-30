import unittest
import uuid
from datetime import datetime, timedelta, timezone
from unittest.mock import patch

from mirror.render_probe import BATCH_SIZE, coverage, make_task, merge, selectable, verify_local_state, verify_state
from mirror.pool import build_pool, utc_round, verify_pool
from mirror.snapshot import build_snapshot, json_bytes, parse_json
from test_pool import nodes, source, RUN_URL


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
    def test_capacity_evicts_by_vpn_status_then_last_seen(self):
        previous = None
        checks = []
        sizes = {}
        # The freshest historical nodes failed, and the oldest passed.
        for hour, (name, outcomes) in enumerate((
            ("verified-old", ["verified"]), ("verified-new", ["verified"]),
            ("unprobed", []), ("unknown", ["failed"]),
            ("failed-old", ["failed", "failed"]), ("failed-new", ["failed", "failed"]),
            ("current", ["failed", "failed"]),
        )):
            # Give every node a distinct configuration so the byte limit can act independently.
            raw = source("8.8.8.8", extra=f"# {name}\n").files["data/vpngate.csv"]
            snapshot = build_snapshot(raw.replace(b"vpn-example,", name.encode() + b","))
            pool = build_pool(snapshot, timestamp(NOW + timedelta(hours=hour)), previous=previous)
            previous = pool.files
            row = next(r for r in nodes(pool) if r["present_in_latest_source"])
            sizes[name] = row["config"]["bytes"]
            for minute, outcome in enumerate(outcomes):
                checks.append(batch(row, NOW + timedelta(hours=7, minutes=minute), outcome,
                                    config=row["openvpn_config_sha256"]))

        order = ["failed-old", "failed-new", "unprobed", "unknown", "verified-old", "verified-new"]
        at = timestamp(NOW + timedelta(hours=8))
        for removed in range(len(order) + 1):
            kept = {"current", *order[removed:]}
            limits = {"MAX_SERVERS": len(kept), "MAX_CONFIG_TOTAL": sum(sizes[name] for name in kept)}
            for field, limit in limits.items():
                with self.subTest(field=field, removed=removed), patch(f"mirror.pool.{field}", limit):
                    result = build_pool(snapshot, at, previous=previous, batches=checks)
                    self.assertEqual(result.report["capacity_evicted"], removed)
                    self.assertEqual({r["hostname"] for r in nodes(result)}, kept)
                    verify_pool(result.index("a" * 40, at, at, RUN_URL), result.files)

    def test_render_https_timing_round_trip(self):
        for milliseconds in (5000, 5001, 10000, 10001):
            with self.subTest(https_ms=milliseconds):
                row = node(1)
                report = batch(row, NOW, "verified")
                report["results"][0].update(connect_ms=12000, https_ms=milliseconds)
                summary = merge({row["id"]: row}, [report], {}, timestamp(NOW), False)
                if milliseconds <= 10000:
                    self.assertEqual(summary["render_batches_applied"], 1)
                    self.assertEqual(row["vpn_probe"]["https_ms"], milliseconds)
                    verify_state(row, timestamp(NOW))
                else:
                    self.assertEqual(summary["render_batches_invalid"], 1)
                    self.assertNotIn("vpn_probe", row)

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

    def test_preflight_and_legacy_interruption_do_not_consume_or_demote_attempts(self):
        old, due, incompatible = node(1), node(2), node(3)
        nodes = {row["id"]: row for row in (old, due, incompatible)}
        seen = NOW - timedelta(hours=11, minutes=15)
        bad = batch(incompatible, NOW, "unknown", attempted=False)
        bad["results"][0]["stage"] = "config"
        merge(nodes, [batch(old, NOW, "unknown", attempted=True),
                      batch(due, seen, "verified"), bad], {}, timestamp(NOW), False)
        merge(nodes, [batch(due, NOW, "unknown", attempted=True)], {}, timestamp(NOW), False)
        self.assertNotIn("attempted_at", old["vpn_probe"])
        self.assertEqual(due["vpn_probe"]["attempted_at"], timestamp(seen))
        self.assertEqual(selectable(nodes.values(), NOW, limit=1), [old])
        self.assertEqual(selectable(nodes.values(), NOW), [old, due])
        counts = coverage(nodes.values(), timestamp(NOW))
        self.assertEqual((counts["no_attempt"], counts["overdue_12h"], counts["expiring_1h"]), (2, 0, 1))
        self.assertEqual(counts["attempted_12h"], 1)
        self.assertEqual(counts["unsupported_profiles"], 1)
        boundary = coverage(nodes.values(), timestamp(seen + timedelta(hours=12)))
        self.assertEqual((boundary["attempted_12h"], boundary["overdue_12h"]), (0, 1))

    def test_full_pool_recovers_from_outages_partial_runs_and_replaced_configs(self):
        # Publish at :00/:30. Attempts from primary and backup wakes finish
        # after the plan is built and are only visible on the next sync.
        rows = [node(i, ("tcp", "udp")[i % 2]) for i in range(5000)]
        for slot in range(76):
            now = NOW + timedelta(minutes=30 * slot)
            if slot >= 24:
                self.assertEqual(coverage(rows, timestamp(now))["attempted_12h"], len(rows), slot)
            if slot in (25, 46):
                for row in rows[:12]:
                    row["openvpn_config_sha256"] = ("b" if slot == 25 else "c") * 64
            work = selectable(rows, now)
            self.assertEqual(len({r["id"] for r in work}), len(work))
            self.assertLessEqual(len(work), BATCH_SIZE)
            if slot in (4, 5, 30, 31, 57, 58):
                continue
            if slot in (7, 33, 60):
                work = work[:150]
            for i, row in enumerate(work):
                finished = now + timedelta(minutes=7 + i // 50 + (9 if slot % 3 else 0))
                previous = row.get("vpn_probe")
                if previous and previous["config_sha256"] == row["openvpn_config_sha256"]:
                    self.assertLess(finished - datetime.fromisoformat(previous["attempted_at"]), timedelta(hours=12))
                row["vpn_probe"] = {"config_sha256": row["openvpn_config_sha256"],
                                    "attempted_at": timestamp(finished), "status": "verified"}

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

    def test_consecutive_failures_use_attempts_not_rounds_or_batch_rate(self):
        for protocol in ("tcp", "udp"):
            row = node(1, protocol)
            row["present_in_latest_source"] = True
            nodes, processed = {row["id"]: row}, {}
            for i, (raw, expected, streak) in enumerate((
                ("verified", "verified", 0),
                ("failed", "unknown", 1),
                ("failed", "failed", 2),
                ("failed", "failed", 3),
                ("verified", "verified", 0),
                ("failed", "unknown", 1),
            )):
                at = NOW + timedelta(minutes=30 * i)
                result = batch(row, at, raw)
                if raw == "failed" and i % 2 == 0:
                    result["results"][0].update(stage="https", connect_ms=1000, https_ms=10000)
                merge(nodes, [result], processed, timestamp(at), True)
                probe = row["vpn_probe"]
                self.assertEqual((probe["status"], probe["consecutive_failures"]), (expected, streak))
                self.assertEqual(probe["checked_at"], timestamp(at))
                self.assertEqual(probe["stage"], result["results"][0]["stage"])
                self.assertIn(row["id"], nodes)
                verify_state(row, timestamp(at))

    def test_stale_duplicate_and_warp_outage_do_not_count(self):
        row = node(0)
        nodes, processed = {row["id"]: row}, {}
        later = NOW + timedelta(minutes=30)
        merge(nodes, [batch(row, NOW, "failed")], processed, timestamp(NOW), True)
        for result in (batch(row, NOW, "failed"), batch(row, NOW - timedelta(minutes=30), "failed"),
                       batch(row, later, "unknown", attempted=False), batch(row, later, "unknown")):
            merge(nodes, [result], processed, timestamp(later), True)
            self.assertEqual(row["vpn_probe"]["status"], "unknown")
            self.assertEqual(row["vpn_probe"]["consecutive_failures"], 1)
        at = later + timedelta(minutes=30)
        merge(nodes, [batch(row, at, "failed")], processed, timestamp(at), True)
        self.assertEqual(row["vpn_probe"]["status"], "failed")
        self.assertEqual(row["vpn_probe"]["consecutive_failures"], 2)
        self.assertIn(row["id"], nodes)

    def test_success_resets_streak_and_stale_failure_cannot_reopen_it(self):
        row = node(0)
        nodes, processed = {row["id"]: row}, {}
        later = NOW + timedelta(minutes=30)
        results = [batch(row, later, "verified"), batch(row, NOW, "failed"), batch(row, later, "failed")]
        merge(nodes, results, processed, timestamp(later), False)
        merge(nodes, [batch(row, NOW, "failed")], processed, timestamp(later), False)
        self.assertEqual(row["vpn_probe"]["status"], "verified")
        self.assertEqual(row["vpn_probe"]["consecutive_failures"], 0)
        self.assertIsNone(row["vpn_probe"]["failure_round"])

    def test_late_success_does_not_mask_a_more_recent_failure(self):
        row = node(0)
        nodes = {row["id"]: row}
        later = NOW + timedelta(minutes=30)
        merge(nodes, [batch(row, later, "failed")], {}, timestamp(later), False)
        merge(nodes, [batch(row, NOW, "verified")], {}, timestamp(later), False)
        self.assertEqual(row["vpn_probe"]["last_success_at"], timestamp(NOW))
        self.assertEqual(row["vpn_probe"]["status"], "unknown")
        self.assertEqual(row["vpn_probe"]["attempted_at"], timestamp(later))
        self.assertEqual(row["vpn_probe"]["consecutive_failures"], 1)

    def test_success_blocks_pruning_in_its_round_but_not_the_next_failure(self):
        row = node(0)
        nodes = {row["id"]: row}
        merge(nodes, [batch(row, NOW, "verified")], {}, timestamp(NOW), True)
        for h in (1, 2, 12, 24, 36):
            at = NOW + timedelta(hours=h)
            merge(nodes, [batch(row, at, "failed")], {}, timestamp(at), True)
            self.assertEqual(row["id"] in nodes, h < 36)
            self.assertEqual(row["vpn_probe"]["status"], "unknown" if h == 1 else "failed")

    def test_new_config_and_legacy_failures(self):
        row = node(0)
        nodes = {row["id"]: row}
        merge(nodes, [batch(row, NOW, "failed")], {}, timestamp(NOW), False)
        for count in (0, 1):
            row["vpn_probe"].update(status="failed", consecutive_failures=count,
                                    failure_round=None if not count else 1)
            merge(nodes, [], {}, timestamp(NOW), False)
            self.assertEqual(row["vpn_probe"]["status"], "unknown")
            self.assertEqual(row["vpn_probe"]["consecutive_failures"], 1)
        row["openvpn_config_sha256"] = "b" * 64
        later = NOW + timedelta(minutes=30)
        new = batch(row, later, "failed", config="b" * 64)
        merge(nodes, [new], {}, timestamp(later), False)
        self.assertEqual(row["vpn_probe"]["consecutive_failures"], 1)
        self.assertEqual(row["vpn_probe"]["status"], "unknown")
        verify_state(row, timestamp(later))

    def test_retries_do_not_accelerate_pruning(self):
        row = node(0)
        nodes = {row["id"]: row}
        for h in (0, 1, 2, 12, 36, 48, 60):
            at = NOW + timedelta(hours=h)
            merge(nodes, [batch(row, at, "failed")], {}, timestamp(at), True)
            self.assertEqual(row["id"] in nodes, h != 60)
            if h:
                self.assertEqual(row["vpn_probe"]["status"], "failed")

    def test_upstream_listing_preserves_streak_and_public_fields(self):
        pool = build_pool(source(), timestamp(NOW))
        row = parse_json(pool.files["pool/servers.json"])["servers"][0]
        public_keys = set(row)
        for i, expected in enumerate(("unknown", "failed", "verified", "unknown"), 1):
            at = NOW + timedelta(minutes=i * 30)
            check = batch(row, at, "verified" if expected == "verified" else "failed",
                          config=row["openvpn_config_sha256"])
            pool = build_pool(source(), timestamp(at), previous=pool.files, batches=[check])
            row = parse_json(pool.files["pool/servers.json"])["servers"][0]
            self.assertTrue(row["present_in_latest_source"])
            self.assertEqual(set(row), public_keys | {"vpn_probe"})
            self.assertEqual(row["vpn_probe"]["status"], expected)
            keys = {"protocol", "probe_source", "config_sha256", "status", "stage", "checked_at",
                    "connect_ms", "https_ms", "consecutive_failures", "failure_round", "attempted_at"}
            if i >= 3:
                keys.add("last_success_at")
            self.assertEqual(set(row["vpn_probe"]), keys)
            verify_pool(pool.index("a" * 40, timestamp(at), timestamp(at), RUN_URL), pool.files)
