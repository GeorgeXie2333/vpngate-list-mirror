import base64
import copy
import csv
import io
import tempfile
import unittest
from datetime import datetime, timedelta, timezone
from pathlib import Path
from unittest.mock import patch

from mirror import MirrorError
from mirror.pool import (build_pool, verify_pool, descriptor, targets, public_ip, utc_round,
                         verify_catalog, read_pool, assemble)
from mirror.pool_consumer import load_pool, load_pool_config
from mirror.pool_consumer import catalog_directory
from mirror.snapshot import build_snapshot, parse_json, json_bytes
from support import fixture, RUN_URL


def at(hours=0):
    return (datetime(2026, 9, 1, tzinfo=timezone.utc) + timedelta(hours=hours)).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def source(only=None, extra=""):
    rows = list(csv.reader(io.StringIO(fixture().decode(), newline="")))
    keys = [x.removeprefix("#") for x in rows[1]]
    output = rows[:2]
    for row in rows[2:]:
        if len(row) <= 1:
            continue
        values = dict(zip(keys, row))
        old = values["IP"]
        ip = "8.8.8.8" if old.endswith(".10") else "1.1.1.1"
        if only and ip != only:
            continue
        config = base64.b64decode(values["OpenVPN_ConfigData_Base64"]).replace(old.encode(), ip.encode()) + extra.encode()
        values.update(IP=ip, OpenVPN_ConfigData_Base64=base64.b64encode(config).decode())
        output.append([values[k] for k in keys])
    output.append(["*"])
    stream = io.StringIO(newline="")
    csv.writer(stream, lineterminator="\r\n").writerows(output)
    return build_snapshot(stream.getvalue().encode())


def nodes(pool):
    return parse_json(pool.files["pool/servers.json"])["servers"]


def index(pool, hour=0):
    return pool.index("a" * 40, at(hour), at(hour), RUN_URL)


class PoolTests(unittest.TestCase):
    def setUp(self):
        self.first = build_pool(source(), at())

    def test_dedup_observations_and_configuration_reuse(self):
        second = build_pool(source(), at(1), previous=self.first.files)
        self.assertEqual(second.server_count, 2)
        self.assertTrue(second.report["config_bytes_reused"])
        for row in nodes(second):
            self.assertEqual(row["first_seen_at"], at())
            self.assertEqual(row["last_seen_at"], at(1))
            self.assertEqual(self.first.files[row["config"]["path"]], second.files[row["config"]["path"]])
        verify_pool(index(second, 1), second.files)

    def test_unregistered_identifier_survives_pool_verification_and_reobservation(self):
        raw = source().files["data/vpngate.csv"].replace(b"vpn-example,", b"_unregistered_vpn335506854,", 1)
        snapshot = build_snapshot(raw)
        first = build_pool(snapshot, at())
        second = build_pool(snapshot, at(1), previous=first.files)
        verify_pool(index(second, 1), second.files)
        row = next(r for r in verify_catalog(index(second, 1), second.files)
                   if r["hostname"] == "_unregistered_vpn335506854")
        self.assertEqual(second.report["added"], 0)
        self.assertEqual(row["first_seen_at"], at())
        self.assertEqual(row["last_seen_at"], at(1))
        self.assertEqual(row["probe_targets"], [{"ip": "8.8.8.8", "port": 443}])
        self.assertEqual(second.files[row["config"]["path"]], first.files[row["config"]["path"]])

    def test_absent_node_keeps_real_last_seen_and_expires_at_seven_days(self):
        second = build_pool(source("1.1.1.1"), at(24), previous=self.first.files)
        absent = next(r for r in nodes(second) if r["ip"] == "8.8.8.8")
        self.assertFalse(absent["present_in_latest_source"])
        self.assertEqual(absent["last_seen_at"], at())
        final = build_pool(source("1.1.1.1"), at(168), previous=second.files)
        self.assertEqual(final.server_count, 1)
        self.assertEqual(final.report["expired"], 1)
        self.assertNotIn(absent["config"]["path"], final.files)

    def test_capacity_evicts_the_absent_node(self):
        with patch("mirror.pool.MAX_SERVERS", 1):
            limited = build_pool(source("1.1.1.1"), at(36), previous=self.first.files)
        self.assertEqual(limited.report["capacity_evicted"], 1)
        self.assertEqual(nodes(limited)[0]["ip"], "1.1.1.1")

    def test_capacity_legacy_tcp_fallback_and_same_time_tiebreak(self):
        raw = source("8.8.8.8", extra="# third config\n").files["data/vpngate.csv"]
        current = build_snapshot(raw.replace(b"vpn-example,", b"vpn-third,"))

        def survivor(pool):
            return next(r for r in nodes(pool) if not r["present_in_latest_source"])

        with patch("mirror.pool.MAX_SERVERS", 2):
            tied = build_pool(current, at(2), previous=self.first.files)
            self.assertEqual(survivor(tied)["id"], max(r["id"] for r in nodes(self.first)))

        previous = build_pool(source("8.8.8.8"), at(1), previous=self.first.files)
        catalog = parse_json(previous.files["pool/servers.json"])
        newer = next(r for r in catalog["servers"] if r["ip"] == "8.8.8.8")
        newer["tcp_probe"].update(status="unreachable", checked_at=at(1), worker_id=0, round=utc_round(at(1)))
        previous.files["pool/servers.json"] = json_bytes(catalog)
        verify_pool(index(previous, 1), previous.files)
        with patch("mirror.pool.MAX_SERVERS", 2):
            limited = build_pool(current, at(2), previous=previous.files)
            self.assertEqual(survivor(limited)["ip"], "1.1.1.1")

        # The byte limit alone still evicts the oldest record, even if a newer one failed.
        config_bytes = sum(r["config"]["bytes"] for r in nodes(previous))
        current_bytes = nodes(build_pool(current, at(2)))[0]["config"]["bytes"]
        with patch("mirror.pool.MAX_CONFIG_TOTAL", config_bytes + current_bytes - 1):
            limited = build_pool(current, at(2), previous=previous.files)
            self.assertEqual(survivor(limited)["ip"], "8.8.8.8")

    def test_targets_fail_closed_for_unknown_transport_or_address(self):
        config = parse_json(next(b for p,b in self.first.files.items() if p.startswith("pool/configs/")))["openvpn_config_base64"]
        ip = "1.1.1.1" if b"1.1.1.1" in base64.b64decode(config) else "8.8.8.8"
        def alter(old,new):
            return base64.b64encode(base64.b64decode(config).replace(old,new)).decode()
        self.assertEqual(targets(config,ip)[1],"tcp")
        self.assertEqual(targets(alter(b"proto tcp",b"proto udp"),ip)[1],"udp")
        self.assertFalse(targets(alter(ip.encode(),b"example.com"),ip)[0])
        self.assertFalse(targets(base64.b64encode(base64.b64decode(config)+b"\nhttp-proxy example.com 80\n").decode(),ip)[0])
        for addr in ("127.0.0.1","10.0.0.1","169.254.169.254","100.64.0.1","::1","::ffff:127.0.0.1","224.0.0.1"):
            self.assertFalse(public_ip(addr))

    def test_catalog_encoding_preserves_rows_and_checks_both_published_layouts(self):
        path = "pool/servers.json"
        compact = self.first.files[path]
        document = parse_json(compact)
        pretty = json_bytes(document)
        self.assertLess(len(compact), len(pretty))
        self.assertEqual([parse_json(line.removesuffix(b",")) for line in compact.split(b"\n")[1:-2]],
                         document["servers"])

        files = {**self.first.files, path: pretty}
        manifest = index(self.first)
        with self.assertRaisesRegex(MirrorError, "integrity mismatch"):
            verify_pool(manifest, files)
        manifest["files"][path] = descriptor(pretty)
        self.assertEqual(verify_pool(manifest, files).files[path], pretty)

        for body in (pretty + b"\n", json_bytes({**document, "unexpected": True})):
            with self.subTest(body_size=len(body)):
                files[path] = body
                manifest["files"][path] = descriptor(body)
                with self.assertRaisesRegex(MirrorError, "derived files mismatch"):
                    verify_pool(manifest, files)

    def test_wrong_hash_or_derived_files_cannot_be_verified(self):
        files = dict(self.first.files)
        files["pool/countries.json"] += b"!"
        with self.assertRaises(MirrorError): verify_pool(index(self.first),files)
        with tempfile.TemporaryDirectory() as directory:
            Path(directory,"pool").mkdir()
            Path(directory,"pool","servers.json").write_bytes(b"{}")
            with self.assertRaises(MirrorError): read_pool(directory)

    def test_empty_pool_catalog_is_valid(self):
        empty = assemble({}, {}, {}, at())
        verify_pool(index(empty),empty.files)
        self.assertEqual(verify_catalog(index(empty),empty.files),[])

    def test_consumer_lazy_config_fallback_and_old_cache(self):
        manifest = index(self.first)
        calls=[]
        def read(url,limit):
            calls.append(url)
            if url.endswith("/pool/latest.json"): return json_bytes(manifest)
            if "cdn.jsdelivr.net" in url: raise TimeoutError()
            return next(body for path,body in self.first.files.items() if url.endswith("/"+path))
        with tempfile.TemporaryDirectory() as directory:
            got, rows = load_pool("a/b",cache=directory,read=read)
            self.assertFalse(any("/configs/" in c for c in calls))
            decoded = load_pool_config("a/b",got,rows[0],cache=directory,read=read)
            self.assertEqual(len(decoded),rows[0]["openvpn_config_bytes"])
            pointer=Path(directory,"current.json").read_bytes()
            manifest["source_fetched_at"]=at(-1)
            with self.assertRaises(MirrorError): load_pool("a/b",cache=directory,read=read)
            self.assertEqual(Path(directory,"current.json").read_bytes(),pointer)

    def test_config_capacity_evicts_old_records_and_not_current_source(self):
        current=next(r for r in nodes(self.first) if r["ip"]=="1.1.1.1")
        with patch("mirror.pool.MAX_CONFIG_TOTAL",current["config"]["bytes"]):
            pool=build_pool(source("1.1.1.1"),at(24),previous=self.first.files)
            self.assertEqual(pool.report["capacity_evicted"],1)
            with self.assertRaises(MirrorError): build_pool(source(),at(24),previous=self.first.files)

    def test_schema_documents_and_shared_fixture_match_produced_protocol(self):
        root=Path(__file__).resolve().parents[1]/"schemas/pool/v1"
        instances={"latest":index(self.first),"servers":parse_json(self.first.files["pool/servers.json"]),
          "countries":parse_json(self.first.files["pool/countries.json"]),
          "probe-plan":parse_json(self.first.files["pool/probe-plan.json"]),
          "state":parse_json(self.first.files["pool/state.json"]),
          "config":parse_json(next(b for p,b in self.first.files.items() if p.startswith("pool/configs/")))}
        for name,instance in instances.items():
            schema=parse_json((root/f"{name}.schema.json").read_bytes())
            self.assertTrue(set(schema["required"]).issubset(instance),name)
            self.assertEqual(schema["properties"]["schema_version"]["const"], 2 if name == "probe-plan" else 1)
        golden=parse_json(Path(__file__).with_name("fixtures").joinpath("pool.json").read_bytes())
        legacy_files = {path: base64.b64decode(body) for path, body in golden["files"].items()}
        legacy_files["pool/probes/000.json"] = b"{}"
        legacy_files["pool/probe-plan.json"] = json_bytes({"schema_version": 1, "bucket_count": 144,
                                                          "source_fetched_at": at()})
        legacy_files["pool/state.json"] = self.first.files["pool/state.json"]
        self.assertEqual(verify_catalog(golden["index"], legacy_files), nodes(self.first))
        legacy_index = copy.deepcopy(golden["index"])
        for path in ("pool/probe-plan.json", "pool/state.json"):
            legacy_index["files"][path] = descriptor(legacy_files[path])
        verify_pool(legacy_index, legacy_files)
        migrated = build_pool(source(), at(1), previous=legacy_files)
        self.assertNotIn("pool/probes/000.json", migrated.files)
        self.assertIn("pool/render-task.json", migrated.files)
        verify_pool(index(self.first), self.first.files)

    def test_partial_existing_cache_or_failed_pointer_cannot_replace_success(self):
        candidate=self.first
        manifest=index(candidate)
        def read(url,limit):
            if url.endswith("latest.json"):return json_bytes(manifest)
            return next(body for path,body in candidate.files.items() if url.endswith("/"+path))
        with tempfile.TemporaryDirectory() as directory:
            load_pool("a/b",cache=directory,read=read)
            before=Path(directory,"current.json").read_bytes()
            candidate=build_pool(source(),at(1),previous=candidate.files)
            manifest=index(candidate,1)
            target=catalog_directory(directory,manifest)/"pool/servers.json"
            target.parent.mkdir(parents=True);target.write_bytes(b"partial")
            with self.assertRaises(MirrorError):load_pool("a/b",cache=directory,read=read)
            self.assertEqual(before,Path(directory,"current.json").read_bytes())
            # A completed candidate may remain, but a failed pointer write must
            # still leave the old success discoverable.
            for path in ("pool/servers.json","pool/countries.json"):
                (catalog_directory(directory,manifest)/path).write_bytes(candidate.files[path])
            with patch("mirror.pool_consumer.atomic_bytes",side_effect=OSError("interrupted")):
                with self.assertRaises(OSError):load_pool("a/b",cache=directory,read=read)
            self.assertEqual(before,Path(directory,"current.json").read_bytes())
