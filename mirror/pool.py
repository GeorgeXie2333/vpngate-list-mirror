"""Rolling observations and Render tunnel results. This module never probes nodes."""

import copy
import ipaddress
import json
import re
import shlex
from dataclasses import dataclass
from datetime import timedelta
from pathlib import Path

from . import MAX_FILE_BYTES, MAX_SERVERS, SOURCE_URL, MirrorError
from .snapshot import json_bytes, parse_json
from .validate import COMMIT, SHA256, decode_config, integer, node_id, parse_utc, sha256

CATALOG_PATHS = ("pool/servers.json", "pool/countries.json")
POOL_PATHS = (*CATALOG_PATHS, "pool/probe-plan.json", "pool/state.json")
POOL_INDEX = "pool/latest.json"
MAX_INDEX = 65536
MAX_CONFIG_TOTAL = 64 * 1024 * 1024
MAX_CONFIG_FILE = 176000
ROUND_SECONDS = 21600
KINDS = {"reachable", "unreachable", "unknown", "not_applicable"}
NODE = re.compile(r"v1:[0-9a-f]{64}\Z")
BATCH = re.compile(r"[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}\Z")
PUBLIC_FIELDS = ("id", "hostname", "ip", "country_code", "country_name", "score", "ping_ms",
                 "speed_bps", "num_vpn_sessions", "openvpn_config_sha256", "openvpn_config_bytes")


def require(condition, message):
    if not condition:
        raise MirrorError(message)


def digest(value):
    return isinstance(value, str) and SHA256.fullmatch(value) is not None


def utc_round(value):
    return int(parse_utc(value).timestamp()) // ROUND_SECONDS


def public_ip(value):
    try:
        ip = ipaddress.ip_address(value)
        return (ip.is_global and not (ip.is_multicast or ip.is_loopback or ip.is_link_local
                or ip.is_reserved or ip.is_unspecified) and "%" not in value
                and ip.ipv4_mapped is None) if ip.version == 6 else (
                    ip.is_global and not (ip.is_multicast or ip.is_reserved or ip.is_unspecified))
    except ValueError:
        return False


def targets(encoded, ip):
    """Deliberately conservative extraction; unsupported semantics stay downloadable."""
    if not public_ip(ip):
        return [], "non_public_ip"
    text = decode_config(encoded).decode("utf-8")
    proto, remotes, block = None, [], None
    for raw in text.splitlines():
        line = raw.strip()
        if not line or line.startswith(("#", ";")):
            continue
        if block:
            if line == f"</{block}>":
                block = None
            continue
        if line.startswith("<"):
            if line == "<connection>":
                return [], "complex_configuration"
            block = line[1:-1]
            continue
        key = line.split(None, 1)[0].removeprefix("--")
        if key in {"config", "connection", "http-proxy", "http-proxy-option", "socks-proxy",
                   "port", "rport", "remote-random-hostname"}:
            return [], "complex_configuration"
        if key not in {"proto", "remote"}:
            continue
        try:
            parts = shlex.split(line, comments=True)
        except ValueError:
            return [], "complex_configuration"
        if key == "proto":
            if len(parts) != 2 or proto is not None:
                return [], "ambiguous_protocol"
            proto = parts[1]
        else:
            remotes.append(parts)
    endpoints, protocols = set(), []
    for parts in remotes:
        if len(parts) not in {3, 4} or parts[1] != ip or not parts[2].isdigit():
            return [], "ambiguous_endpoint"
        port = int(parts[2])
        if not 1 <= port <= 65535:
            return [], "ambiguous_endpoint"
        transport = parts[3] if len(parts) == 4 else proto
        protocols.append(transport)
        if transport not in {"tcp", "tcp4", "tcp6", "tcp-client", "tcp4-client", "tcp6-client"}:
            continue
        if ("4" in transport and ":" in ip) or ("6" in transport and ":" not in ip):
            return [], "ambiguous_protocol"
        endpoints.add((ip, port))
    if protocols and all(p in {"udp", "udp4", "udp6"} for p in protocols):
        return [], "udp"
    if not protocols or any(p not in {"tcp", "tcp4", "tcp6", "tcp-client", "tcp4-client", "tcp6-client"}
                            for p in protocols) or not 1 <= len(endpoints) <= 8:
        return [], "ambiguous_protocol"
    return [{"ip": addr, "port": port} for addr, port in sorted(endpoints)], "tcp"


def fresh_probe(reason):
    return {"status": "not_applicable" if reason == "udp" else "unknown",
            "probe_source": "cloudflare_workers", "checked_at": None, "last_success_at": None,
            "round": None, "worker_id": None, "consecutive_failures": 0,
            "last_failure_round": None, "connect_ms": None, "connected_endpoint": None}


def descriptor(body):
    return {"sha256": sha256(body), "bytes": len(body)}


def config_file(server):
    body = json_bytes({"schema_version": 1, "kind": "vpngate-pool-config",
                       **{key: server[key] for key in ("openvpn_config_base64", "openvpn_config_sha256",
                                                        "openvpn_config_bytes")}})
    path = f"pool/configs/{server['openvpn_config_sha256']}.json"
    return path, body


def observed(server, at, old=None):
    endpoints, reason = targets(server["openvpn_config_base64"], server["ip"])
    path, body = config_file(server)
    same = old and old["openvpn_config_sha256"] == server["openvpn_config_sha256"]
    probe = copy.deepcopy(old["tcp_probe"]) if same else fresh_probe(reason)
    row = {**{key: server[key] for key in PUBLIC_FIELDS}, "first_seen_at": old["first_seen_at"] if old else at,
            "last_seen_at": at, "present_in_latest_source": True,
            "config": {"path": path, **descriptor(body)}, "probe_targets": endpoints,
            "probe_reason": reason, "tcp_probe": probe}
    if same and "vpn_probe" in old:
        row["vpn_probe"] = dict(old["vpn_probe"])
    if same and "local_vpn_probe" in old:
        row["local_vpn_probe"] = old["local_vpn_probe"]
    return row, path, body


def countries(nodes):
    groups = {}
    for row in nodes:
        entry = groups.setdefault(row["country_code"], {"names": set(), "server_count": 0})
        entry["server_count"] += 1
        if row["country_name"]:
            entry["names"].add(row["country_name"])
    return [{"code": code, "names": sorted(value["names"]), "server_count": value["server_count"]}
            for code, value in sorted(groups.items(), key=lambda item: (item[0] is None, item[0] or ""))]


@dataclass
class PoolSnapshot:
    files: dict
    source_fetched_at: str
    server_count: int
    report: dict

    def index(self, commit, generated_at, index_at, run_url):
        return {"kind": "vpngate-pool", "schema_version": 1, "source_url": SOURCE_URL,
                "source_fetched_at": self.source_fetched_at, "generated_at": generated_at,
                "index_generated_at": index_at, "data_commit": commit, "server_count": self.server_count,
                "files": {path: descriptor(self.files[path]) for path in POOL_PATHS}, "workflow_run_url": run_url}


def pool_servers_bytes(common, rows):
    """Encode the v1 envelope with one compact JSON object per server line."""
    encode = json.JSONEncoder(ensure_ascii=False, sort_keys=True, separators=(",", ":"), allow_nan=False).encode
    header = encode(common)[:-1]  # Keep the envelope open for the servers array.
    records = ",\n".join(map(encode, rows))
    return (header + ',"servers":[\n' + records + '\n]}\n').encode("utf-8")


def assemble(nodes, configs, processed, fetched_at, report=None):
    rows = sorted(nodes.values(), key=lambda row: row["id"])
    common = {"kind": "vpngate-pool", "schema_version": 1, "source_fetched_at": fetched_at,
              "server_count": len(rows)}
    files = {CATALOG_PATHS[0]: pool_servers_bytes(common, rows),
             "pool/countries.json": json_bytes({**common, "countries": countries(rows)}),
             "pool/state.json": json_bytes({"schema_version": 1, "processed_batches": processed})}
    for row in rows:
        files[row["config"]["path"]] = configs[row["config"]["path"]]
    from .render_probe import TASK, make_task
    files[TASK] = make_task(rows, fetched_at)
    plan = {"schema_version": 2, "source_fetched_at": fetched_at, "slot": parse_json(files[TASK])["slot"],
            "render_task": {"path": TASK, **descriptor(files[TASK])}}
    files["pool/probe-plan.json"] = json_bytes(plan)
    require(all(len(body) <= MAX_FILE_BYTES for body in files.values()), "Pool file exceeds size limit")
    require(len(files["pool/probe-plan.json"]) <= MAX_INDEX, "Probe manifest exceeds size limit")
    return PoolSnapshot(files, fetched_at, len(rows), report or {})


def _eviction_order(nodes):
    from .render_probe import current_probe

    # Keep age-only eviction when just the configuration byte limit is exceeded.
    over_node_limit = len(nodes) > MAX_SERVERS

    def priority(row):
        rank = 1
        if over_node_limit:
            status = current_probe(row).get("status")
            if status == "failed" or (status is None and row["tcp_probe"]["status"] == "unreachable"):
                rank = 0
            elif status == "verified":
                rank = 2
        return rank, row["last_seen_at"], row["id"]

    return sorted((row for row in nodes.values() if not row["present_in_latest_source"]), key=priority)


def build_pool(snapshot, fetched_at, *, previous=None, seed=None, batches=(), vpn_prune=False, local_sweep=None):
    nodes, configs, processed = {}, {}, {}
    if previous:
        nodes = {r["id"]: copy.deepcopy(r) for r in parse_json(previous["pool/servers.json"])["servers"]}
        configs = {p: b for p, b in previous.items() if p.startswith("pool/configs/")}
        processed = dict(parse_json(previous["pool/state.json"])["processed_batches"])
    elif seed:
        seed_index, seed_files = seed
        for server in parse_json(seed_files["data/servers.json"])["servers"]:
            row, path, body = observed(server, seed_index["fetched_at"])
            nodes[row["id"]], configs[path] = row, body
    for row in nodes.values():
        row["present_in_latest_source"] = False
    added, changed, reused = 0, 0, 0
    for server in parse_json(snapshot.files["data/servers.json"])["servers"]:
        old = nodes.get(server["id"])
        added += old is None
        changed += bool(old and old["openvpn_config_sha256"] != server["openvpn_config_sha256"])
        row, path, body = observed(server, fetched_at, old)
        if configs.get(path) == body:
            reused += len(body)
        nodes[row["id"]], configs[path] = row, body
    from .render_probe import coverage, merge
    results = (item for item in batches if isinstance(item, dict) and item.get("schema_version") == 3)
    result = merge(nodes, results, processed, fetched_at, vpn_prune, local_sweep)
    expired = [key for key, row in nodes.items() if parse_utc(fetched_at) - parse_utc(row["last_seen_at"]) >= timedelta(days=7)]
    for key in expired:
        del nodes[key]

    def fits():
        if len(nodes) > MAX_SERVERS:
            return False
        paths = {r["config"]["path"] for r in nodes.values()}
        return sum(len(configs[p]) for p in paths) <= MAX_CONFIG_TOTAL

    evicted = 0
    if not fits():
        for row in _eviction_order(nodes):
            del nodes[row["id"]]
            evicted += 1
            if fits():
                break
        else:
            raise MirrorError("Current source exceeds pool capacity")
    processed = {key: value for key, value in processed.items() if value >= utc_round(fetched_at) - 2}
    result.update(added=added, configs_changed=changed, config_bytes_reused=reused,
                  expired=len(expired), capacity_evicted=evicted, server_count=len(nodes),
                  vpn_prune_enabled=vpn_prune, vpn_coverage=coverage(nodes.values(), fetched_at))
    return assemble(nodes, configs, processed, fetched_at, result)


def validate_pool_index(index):
    require(isinstance(index, dict) and index.get("kind") == "vpngate-pool" and type(index.get("schema_version")) is int
            and index["schema_version"] == 1, "Unsupported pool schema")
    require(index.get("source_url") == SOURCE_URL, "Wrong pool source")
    require(isinstance(index.get("data_commit"), str) and COMMIT.fullmatch(index["data_commit"]), "Invalid pool commit")
    times = [parse_utc(index.get(key)) for key in ("source_fetched_at", "generated_at", "index_generated_at")]
    require(times[2] >= max(times[:2]), "Invalid pool times")
    integer(index.get("server_count"), 0, MAX_SERVERS, "Pool count")
    require(isinstance(index.get("files"), dict) and set(index["files"]) == set(POOL_PATHS), "Invalid pool manifest")
    for path, meta in index["files"].items():
        require(isinstance(meta, dict) and digest(meta.get("sha256")), "Invalid pool file hash")
        integer(meta.get("bytes"), 1, MAX_INDEX if path == "pool/probe-plan.json" else MAX_FILE_BYTES, "Pool file size")
    require(len(json_bytes(index)) <= MAX_INDEX, "Oversized pool index")
    return index


def check_bytes(body, meta):
    require(isinstance(body, bytes) and len(body) == meta["bytes"] and sha256(body) == meta["sha256"], "Pool integrity mismatch")


def verify_catalog(index, files):
    validate_pool_index(index)
    for path in CATALOG_PATHS:
        check_bytes(files.get(path), index["files"][path])
    catalog = parse_json(files[CATALOG_PATHS[0]])
    groups = parse_json(files[CATALOG_PATHS[1]])
    for document in (catalog, groups):
        require(document.get("kind") == "vpngate-pool" and type(document.get("schema_version")) is int and document["schema_version"] == 1
                and document.get("server_count") == index["server_count"]
                and document.get("source_fetched_at") == index["source_fetched_at"], "Mixed pool catalog")
    rows = catalog.get("servers")
    require(isinstance(rows, list) and len(rows) == index["server_count"], "Wrong pool count")
    ids, config_sizes = [], {}
    for row in rows:
        require(row["id"] == node_id(row["hostname"], row["ip"]), "Invalid pool node ID")
        require(row["country_code"] is None or re.fullmatch(r"[A-Z]{2}", row["country_code"]), "Invalid country code")
        require(row["country_name"] is None or isinstance(row["country_name"], str), "Invalid country name")
        for key in ("score", "ping_ms", "speed_bps", "num_vpn_sessions"):
            if row[key] is not None:
                integer(row[key], 0, 2**53 - 1, key)
        require(parse_utc(row["first_seen_at"]) <= parse_utc(row["last_seen_at"]) <= parse_utc(index["source_fetched_at"]), "Invalid observation times")
        require(type(row["present_in_latest_source"]) is bool, "Invalid presence flag")
        require(not row["present_in_latest_source"] or row["last_seen_at"] == index["source_fetched_at"], "Wrong current observation time")
        require(digest(row["openvpn_config_sha256"]), "Invalid config content hash")
        integer(row["openvpn_config_bytes"], 1, 131072, "Config content size")
        meta = row["config"]
        require(meta["path"] == f"pool/configs/{row['openvpn_config_sha256']}.json" and digest(meta["sha256"]), "Invalid config reference")
        integer(meta["bytes"], 1, MAX_CONFIG_FILE, "Config file size")
        require(meta["path"] not in config_sizes or config_sizes[meta["path"]] == meta, "Conflicting config references")
        config_sizes[meta["path"]] = meta
        if "vpn_probe" in row:
            from .render_probe import verify_state
            verify_state(row, index["index_generated_at"])
        if "local_vpn_probe" in row:
            from .render_probe import verify_local_state
            verify_local_state(row, index["index_generated_at"])
        probe = row["tcp_probe"]
        require(probe["status"] in KINDS and probe["probe_source"] == "cloudflare_workers", "Invalid probe state")
        integer(probe["consecutive_failures"], 0, 10000, "Failure count")
        for key in ("round", "last_failure_round", "worker_id", "connect_ms"):
            if probe[key] is not None:
                integer(probe[key], 0, 1 if key == "worker_id" else 3000 if key == "connect_ms" else 10**9, key)
        for key in ("checked_at", "last_success_at"):
            if probe[key] is not None:
                require(parse_utc(probe[key]) <= parse_utc(index["index_generated_at"]) + timedelta(minutes=5), "Future probe time")
        require(probe["last_failure_round"] is not None or probe["consecutive_failures"] == 0, "Inconsistent failure state")
        require((probe["checked_at"] is None) == (probe["round"] is None) == (probe["worker_id"] is None), "Incomplete probe identity")
        require(probe["round"] is None or utc_round(probe["checked_at"]) in {probe["round"], probe["round"] + 1}, "Invalid probe round")
        require(probe["last_success_at"] is None or (probe["checked_at"] is not None and parse_utc(probe["last_success_at"]) <= parse_utc(probe["checked_at"])), "Invalid success time")
        if "last_attempted_at" in probe:
            require(probe.get("last_attempt_status") in {"reachable", "unreachable", "unknown"}, "Invalid attempt status")
            attempt_at = parse_utc(probe["last_attempted_at"])
            require(attempt_at <= parse_utc(index["index_generated_at"]) + timedelta(minutes=5)
                    and (probe["checked_at"] is None or parse_utc(probe["checked_at"]) <= attempt_at), "Invalid attempt time")
        require(not probe["consecutive_failures"] or (probe["last_failure_round"] == probe["round"] and probe["status"] == "unreachable"), "Invalid failure round")
        require(isinstance(row["probe_targets"], list) and len(row["probe_targets"]) <= 8, "Invalid targets")
        for endpoint in row["probe_targets"]:
            require(endpoint["ip"] == row["ip"] and public_ip(endpoint["ip"]), "Non-public probe target")
            integer(endpoint["port"], 1, 65535, "Target port")
        require((probe["status"] == "reachable") == (probe["connected_endpoint"] is not None and probe["connect_ms"] is not None), "Invalid connected endpoint")
        require(probe["connected_endpoint"] is None or probe["connected_endpoint"] in row["probe_targets"], "Unlisted connected endpoint")
        ids.append(row["id"])
    require(ids == sorted(set(ids)), "Unsorted or duplicate pool IDs")
    require(groups.get("countries") == countries(rows), "Pool country mismatch")
    require(sum(m["bytes"] for m in config_sizes.values()) <= MAX_CONFIG_TOTAL, "Pool configuration capacity exceeded")
    return rows


def verify_config(row, body):
    check_bytes(body, row["config"])
    config = parse_json(body)
    require(config.get("kind") == "vpngate-pool-config" and type(config.get("schema_version")) is int and config["schema_version"] == 1, "Unsupported config schema")
    decoded = decode_config(config["openvpn_config_base64"])
    require(sha256(decoded) == row["openvpn_config_sha256"] == config["openvpn_config_sha256"]
            and len(decoded) == row["openvpn_config_bytes"] == config["openvpn_config_bytes"], "Config content mismatch")
    return decoded


def verify_pool(index, files):
    rows = verify_catalog(index, files)
    for path in POOL_PATHS:
        check_bytes(files.get(path), index["files"][path])
    for row in rows:
        body = files.get(row["config"]["path"])
        verify_config(row, body)
        endpoints, reason = targets(parse_json(body)["openvpn_config_base64"], row["ip"])
        require((row["probe_targets"], row["probe_reason"]) == (endpoints, reason), "Wrong derived probe targets")
    state = parse_json(files["pool/state.json"])
    require(type(state.get("schema_version")) is int and state["schema_version"] == 1 and isinstance(state.get("processed_batches"), dict), "Invalid pool state")
    for key, value in state["processed_batches"].items():
        require(BATCH.fullmatch(key) is not None, "Invalid processed batch ID")
        integer(value, 0, 10**9, "Processed round")
    from .render_probe import TASK, verify_task
    plan = parse_json(files["pool/probe-plan.json"])
    require(plan.get("source_fetched_at") == index["source_fetched_at"], "Mixed probe plan")
    expected = assemble({r["id"]: r for r in rows}, files, state["processed_batches"], index["source_fetched_at"])
    if plan.get("schema_version") == 2:
        servers_path = CATALOG_PATHS[0]
        if files[servers_path] != expected.files[servers_path]:
            # Older v1 snapshots used the shared indented encoder. Compare its
            # canonical bytes too, after verifying the published digest above.
            expected.files[servers_path] = json_bytes(parse_json(expected.files[servers_path]))
        require(expected.files.keys() == files.keys() and all(
            files[path] == body for path, body in expected.files.items() if path not in {TASK, "pool/probe-plan.json"}
        ), "Pool derived files mismatch")
        reference = plan.get("render_task", {})
        require(isinstance(reference, dict) and reference.get("path") == TASK, "Wrong Render task path")
        check_bytes(files.get(TASK), reference)
        verify_task(parse_json(files[TASK]), rows, index["source_fetched_at"], plan.get("slot"))
    else:
        # Load the previous catalog during migration. Its retired scheduler files
        # are never used by the Render planner and leave the next publication.
        require(plan.get("schema_version") == 1 and plan.get("bucket_count") == 144, "Unsupported probe plan")
        legacy_paths = files.keys() - expected.files.keys()
        require(all(path == "pool/task-plan.json" or re.fullmatch(
            r"pool/(?:probes/[0-9]{3}|tasks/[01]-[0-9]+)\.json", path
        ) for path in legacy_paths), "Unexpected legacy pool file")
        if "render_task" in plan:
            require(plan["render_task"].get("path") == TASK, "Wrong Render task path")
            check_bytes(files.get(TASK), plan["render_task"])
    return expected


def read_pool(root):
    root = Path(root)
    path = root / POOL_INDEX
    if not path.exists():
        require(not (root / "pool").exists() or not any((root / "pool").iterdir()), "Pool exists without an index")
        return None, None
    require(path.stat().st_size <= MAX_INDEX, "Oversized pool index")
    index = validate_pool_index(parse_json(path.read_bytes()))
    files = {}
    for item in (root / "pool").rglob("*"):
        if item.is_file() and item != path:
            require(not item.is_symlink() and item.stat().st_size <= MAX_FILE_BYTES, "Invalid pool file")
            files[item.relative_to(root).as_posix()] = item.read_bytes()
    verify_pool(index, files)
    return index, files
