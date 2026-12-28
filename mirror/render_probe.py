"""Plan Render batches and merge tunnel observations independently of TCP pings."""

from datetime import timedelta

from . import MirrorError
from .pool import BATCH, NODE, digest, integer, require, utc_round
from .snapshot import json_bytes
from .validate import COMMIT, parse_utc

TASK = "pool/render-task.json"
BATCH_SIZE = 250
WINDOW = timedelta(hours=12)
# Queue regular work at nine hours. A full pool takes 20 ideal half-hour
# batches, leaving up to four spare slots per window for disruptions.
LEAD = timedelta(hours=3)
RETRY = timedelta(hours=1)
SLOT_SECONDS = 1800
PROTOCOLS = {"tcp", "udp"}
STAGES = {"connected", "openvpn", "https", "warp", "config", "config_fetch", "resource", "control"}


def current_probe(row):
    probe = row.get("vpn_probe") or {}
    return probe if probe.get("config_sha256") == row["openvpn_config_sha256"] else {}


def selectable(rows, now, limit=BATCH_SIZE):
    def priority(row):
        probe = current_probe(row)
        attempted = probe.get("attempted_at")
        regular = parse_utc(attempted) + WINDOW if attempted else parse_utc(row["first_seen_at"])
        # A failed preflight must not demote an untested node below recurring
        # work indefinitely. Only incompatible profiles need a cooldown.
        if not attempted and probe.get("stage") == "config" and probe.get("checked_at"):
            retry = parse_utc(probe["checked_at"]) + RETRY
            return (1 if retry <= now else 2, retry, row["id"])
        if regular <= now + LEAD:
            return (0, regular, row["id"])
        if attempted and probe.get("status") == "unknown" and now - parse_utc(attempted) >= RETRY:
            return (1, regular, row["id"])
        return (2, regular, row["id"])

    ranked = sorted(((priority(row), row) for row in rows), key=lambda item: item[0])
    return [row for (group, _, _), row in ranked if group < 2][:limit]


def task_target(row):
    return {"id": row["id"], "ip": row["ip"], "protocol": row["probe_reason"],
            "config_sha256": row["openvpn_config_sha256"], "config": row["config"]}


def make_task(rows, fetched_at):
    now = parse_utc(fetched_at)
    eligible = [row for row in rows if row["probe_reason"] in PROTOCOLS]

    controls = []
    for protocol in sorted(PROTOCOLS):
        candidates = [row for row in eligible if row["probe_reason"] == protocol and
                      (row["present_in_latest_source"] or current_probe(row).get("status") == "verified")]

        def control_priority(row):
            success = current_probe(row).get("last_success_at")
            recent = parse_utc(success) if success else None
            return (-(recent.timestamp() if recent and now - recent <= WINDOW else 0),
                    -parse_utc(row["last_seen_at"]).timestamp(), row["id"])

        addresses = set()
        for row in sorted(candidates, key=control_priority):
            if row["ip"] in addresses:
                continue
            addresses.add(row["ip"])
            controls.append(task_target(row))
            if len(addresses) == 2:
                break
    # Source fetches start near :29/:59. Pick the cycle the snapshot is preparing.
    slot = int(now.timestamp() + 300) // SLOT_SECONDS
    return json_bytes({"schema_version": 1, "slot": slot, "source_fetched_at": fetched_at,
                         "targets": [task_target(row) for row in selectable(eligible, now)],
                       "controls": controls})


def verify_task(task, rows, fetched_at, slot):
    require(isinstance(task, dict) and task.get("schema_version") == 1 and task.get("source_fetched_at") == fetched_at and
            slot == int(parse_utc(fetched_at).timestamp() + 300) // SLOT_SECONDS and task.get("slot") == slot,
            "Invalid Render task identity")
    by_id = {row["id"]: row for row in rows}
    for key, limit in (("targets", BATCH_SIZE), ("controls", 4)):
        group = task.get(key)
        require(isinstance(group, list) and len(group) <= limit, "Invalid Render sample size")
        seen = set()
        for target in group:
            require(isinstance(target, dict) and isinstance(target.get("id"), str), "Invalid Render target")
            row = by_id.get(target["id"])
            require(row and row["id"] not in seen and row["probe_reason"] in PROTOCOLS and target == task_target(row),
                    "Render target differs from the verified catalog")
            seen.add(row["id"])


def check_result(result, *, https_limit=10_000):
    require(isinstance(result, dict) and NODE.fullmatch(result["id"]) and
            digest(result["config_sha256"]) and result["protocol"] in PROTOCOLS, "Invalid VPN probe identity")
    status, stage = result["status"], result["stage"]
    require(status in {"verified", "failed", "unknown"} and stage in STAGES and
            type(result["attempted"]) is bool, "Invalid VPN probe outcome")
    require(status == "unknown" or result["attempted"], "Missing VPN attempt")
    require((stage == "connected") == (status == "verified") and
            (status != "failed" or stage in {"openvpn", "https"}), "Invalid VPN probe stage")
    for key, limit in (("connect_ms", 15000), ("https_ms", https_limit)):
        if result[key] is not None:
            integer(result[key], 0, limit, "Invalid VPN timing")
    require(status != "verified" or (result["connect_ms"] is not None and result["https_ms"] is not None),
            "Missing successful VPN timing")
    return parse_utc(result["checked_at"])


def check_local_result(result):
    checked = check_result(result, https_limit=5000)
    for name in ("attempts", "successes", "confirmed_failures"):
        integer(result[name], 0, 10, f"Invalid local probe {name}")
    require(result["successes"] + result["confirmed_failures"] <= result["attempts"] and
            result["attempted"] == bool(result["attempts"]), "Inconsistent local attempt counts")
    silent = result.get("udp_no_responses", 0)
    integer(silent, 0, result["confirmed_failures"], "Invalid local UDP no-response count")
    require(silent == 0 or result["protocol"] == "udp", "Only UDP probes can report UDP no-response evidence")
    success = result.get("last_success_at")
    require((result["status"] == "verified") == bool(result["successes"]) == bool(success), "Inconsistent local success")
    if success:
        require(parse_utc(success) <= checked, "Future local probe success")
    if result["status"] == "failed":
        require(result["attempts"] == 10 and (silent or result["confirmed_failures"] >= 2), "Unconfirmed local failure")
        first, last = (parse_utc(result[key]) for key in ("first_confirmed_failure_at", "last_confirmed_failure_at"))
        if silent:
            require(result["stage"] == "openvpn" and first <= last <= checked, "Invalid UDP no-response observation")
        else:
            require(first + timedelta(hours=6) <= last <= checked, "Local failure confirmations are too close")
    return checked


def _prune_round(at):
    return int(at.timestamp()) // int(WINDOW.total_seconds())


def _apply_render_result(node, result, at):
    """Return whether this new failure completes three absent 12-hour rounds."""
    old = current_probe(node)
    checked = result["checked_at"]
    status = result["status"]
    previous = old.get("checked_at", "")
    # A retransmission, or the old provisional/final pair, is a single attempt.
    # The first failure is published as unknown, so compare its stage too.
    if checked < previous or checked < (old.get("attempted_at") or ""):
        # A late success still belongs in history, but cannot replace a
        # newer observation or erase a later failure.
        if status == "verified" and checked > (old.get("last_success_at") or ""):
            old["last_success_at"] = checked
        return False
    if checked == previous:
        if old["status"] == "verified" or status == "unknown":
            return False
        if status == "failed" and old["stage"] in {"openvpn", "https"}:
            return False

    probe = dict(old)
    if result["attempted"] and result["stage"] not in {"warp", "resource", "config", "config_fetch"}:
        probe["attempted_at"] = checked
    failures = old.get("consecutive_failures", 0)
    first_round = old.get("failure_round")
    prune_candidate = False
    if status == "verified":
        probe["last_success_at"] = checked
        failures, first_round = 0, None
    elif status == "failed":
        # Count actual attempts, including retries within the same round and
        # nodes still advertised upstream. Pruning has a separate time guard.
        failures = min(failures + 1, 10000)
        status = "failed" if failures >= 2 else "unknown"
        round_id = _prune_round(at)
        if (first_round is None or node["present_in_latest_source"] or previous <= node["last_seen_at"]
                or old["stage"] not in {"openvpn", "https"}
                or _prune_round(parse_utc(previous)) < round_id - 1):
            first_round = round_id
        # A success in any of the three rounds still vetoes early deletion.
        success = probe.get("last_success_at")
        prune_candidate = (round_id - first_round >= 2 and
                           (not success or _prune_round(parse_utc(success)) < round_id - 2))
    elif old.get("attempted_at"):
        # Infrastructure errors are not observations of the VPN. Preserve
        # the last verdict and its timestamp, including for legacy progress.
        node["vpn_probe"] = probe
        return False

    probe.update({key: result[key] for key in
                  ("config_sha256", "protocol", "stage", "checked_at", "connect_ms", "https_ms")})
    probe.update(status=status, probe_source="render_warp", consecutive_failures=failures, failure_round=first_round)
    node["vpn_probe"] = probe
    return prune_candidate


def _normalize_single_failures(nodes):
    # Older publishers marked a single failure as failed and only counted
    # failures for absent nodes. Never infer a failure from unknown/control.
    for node in nodes.values():
        probe = current_probe(node)
        if probe.get("status") == "failed" and probe["consecutive_failures"] < 2:
            probe["status"] = "unknown"
            if not probe["consecutive_failures"]:
                probe["consecutive_failures"] = 1
                probe["failure_round"] = _prune_round(parse_utc(probe["checked_at"]))


def merge(nodes, batches, processed, fetched_at, prune, local_sweep=None):
    _normalize_single_failures(nodes)
    now = parse_utc(fetched_at)
    events = []
    invalid = applied = local_applied = 0
    for batch in batches:
        try:
            key = batch["batch_id"]
            require(BATCH.fullmatch(key), "Invalid Render batch ID")
            if key in processed:
                continue
            source = batch.get("probe_source", "render_warp")
            require(source == "render_warp" or (source == "local_warp" and isinstance(local_sweep, str) and
                    COMMIT.fullmatch(local_sweep) and batch.get("sweep_commit") == local_sweep), "Unexpected probe source or sweep")
            end = parse_utc(batch["finished_at"])
            start = parse_utc(batch["started_at"])
            require(now - WINDOW <= end <= now + timedelta(minutes=5) and
                    0 <= (end - start).total_seconds() <= 15 * 60 and
                    batch["round"] == utc_round(batch["finished_at"]), "Stale Render batch")
            rows = batch["results"]
            require(isinstance(rows, list) and 1 <= len(rows) <= 50, "Invalid Render batch size")
            check = check_local_result if source == "local_warp" else check_result
            times = [check(row) for row in rows]
            require(all(start <= at <= end for at in times) and
                    len({row["id"] for row in rows}) == len(rows), "Invalid Render batch observations")
        except (KeyError, ValueError, TypeError, MirrorError):
            invalid += 1
            continue
        processed[key] = batch["round"]
        if source == "local_warp":
            local_applied += 1
        else:
            applied += 1
        events.extend((at, row, source) for at, row in zip(times, rows))

    rank = {"unknown": 0, "failed": 1, "verified": 2}
    eligible_to_prune = set()
    local_to_prune = set()
    for at, result, source in sorted(events, key=lambda item: (item[0], rank[item[1]["status"]])):
        node = nodes.get(result["id"])
        if not node or result["config_sha256"] != node["openvpn_config_sha256"] or result["protocol"] != node["probe_reason"]:
            continue
        if source == "local_warp":
            current = node.get("local_vpn_probe", {})
            if result["checked_at"] > current.get("checked_at", ""):
                keys = ("config_sha256", "protocol", "status", "stage", "checked_at", "connect_ms", "https_ms", "attempts",
                        "successes", "confirmed_failures", "last_success_at", "first_confirmed_failure_at", "last_confirmed_failure_at")
                node["local_vpn_probe"] = {key: result.get(key) for key in keys} | {"probe_source": source, "sweep_commit": local_sweep}
                if "udp_no_responses" in result:
                    node["local_vpn_probe"]["udp_no_responses"] = result["udp_no_responses"]
                if result["status"] == "failed":
                    local_to_prune.add(result["id"])
            continue
        if _apply_render_result(node, result, at):
            eligible_to_prune.add(result["id"])
        elif result["status"] == "verified":
            eligible_to_prune.discard(result["id"])

    removed = 0
    if prune:
        for key in eligible_to_prune:
            node = nodes[key]
            probe = current_probe(node)
            if (not node["present_in_latest_source"] and now - parse_utc(node["last_seen_at"]) >= timedelta(days=1)
                    and probe.get("consecutive_failures", 0) >= 3 and probe.get("status") == "failed"):
                del nodes[key]
                removed += 1
    local_removed = 0
    for key in local_to_prune.intersection(nodes):
        node = nodes[key]
        local = node["local_vpn_probe"]
        success = current_probe(node).get("last_success_at")
        if (local["status"] == "failed" and not node["present_in_latest_source"] and
                now - parse_utc(node["last_seen_at"]) >= timedelta(days=1) and
                (not success or parse_utc(success) < parse_utc(local["first_confirmed_failure_at"]))):
            del nodes[key]
            local_removed += 1
    return {"render_batches_applied": applied, "render_batches_invalid": invalid,
            "render_pruned": removed, "local_sweep_batches_applied": local_applied, "local_sweep_pruned": local_removed}


def coverage(rows, fetched_at):
    now = parse_utc(fetched_at)
    totals = dict.fromkeys(("verified", "failed", "unknown", "unattempted", "overdue_12h",
                            "no_attempt", "expiring_1h"), 0)
    oldest = None
    unsupported = 0
    for row in rows:
        if row["probe_reason"] not in PROTOCOLS:
            unsupported += 1
            continue
        probe = current_probe(row)
        if probe.get("stage") == "config" and now - parse_utc(probe["checked_at"]) < WINDOW:
            unsupported += 1
        attempted = probe.get("attempted_at")
        age = now - parse_utc(attempted or row["first_seen_at"])
        if attempted and age < WINDOW:
            totals[probe["status"]] += 1
            if age >= WINDOW - timedelta(hours=1):
                totals["expiring_1h"] += 1
        else:
            totals["unattempted"] += 1
            totals["overdue_12h" if attempted else "no_attempt"] += 1
            oldest = max(oldest or 0, int(age.total_seconds()))
    totals["attempted_12h"] = sum(totals[key] for key in ("verified", "failed", "unknown"))
    totals["oldest_unattempted_seconds"] = oldest
    totals["unsupported_profiles"] = unsupported
    return totals


def verify_state(row, index_at):
    probe = row["vpn_probe"]
    require(isinstance(probe, dict) and probe["probe_source"] == "render_warp" and
            probe["config_sha256"] == row["openvpn_config_sha256"] and
            probe["protocol"] == row["probe_reason"], "Invalid VPN probe state")
    checked = check_result({**probe, "id": row["id"], "attempted": bool(probe.get("attempted_at"))})
    require(checked <= parse_utc(index_at) + timedelta(minutes=5), "Future VPN result")
    for key in ("attempted_at", "last_success_at"):
        if probe.get(key) is not None:
            require(parse_utc(probe[key]) <= parse_utc(index_at) + timedelta(minutes=5), "Future VPN observation")
    count = probe["consecutive_failures"]
    integer(count, 0, 10000, "Invalid VPN failure count")
    if probe["failure_round"] is not None:
        integer(probe["failure_round"], 0, 10**9, "Invalid VPN failure round")
    require((count == 0) == (probe["failure_round"] is None), "Inconsistent VPN failure state")


def verify_local_state(row, index_at):
    probe = row["local_vpn_probe"]
    require(isinstance(probe, dict) and probe["probe_source"] == "local_warp" and COMMIT.fullmatch(probe["sweep_commit"]) and
            probe["config_sha256"] == row["openvpn_config_sha256"] and probe["protocol"] == row["probe_reason"],
            "Invalid local VPN probe state")
    checked = check_local_result({**probe, "id": row["id"], "attempted": bool(probe["attempts"])})
    require(checked <= parse_utc(index_at) + timedelta(minutes=5), "Future local VPN result")
