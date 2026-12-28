#!/usr/bin/env python3
"""Temporary: what publish.py must refuse to publish, and what it must refuse to pass."""
import importlib.util
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("publish", HERE / "publish.py")
publish = importlib.util.module_from_spec(spec)
spec.loader.exec_module(publish)

OLD, NEW = "3.7.0", "3.7.3"
TOKEN = "abcdef.0123456789abcdef"
# The two examples that survived the old redactor, and a few more.
SECRETS = {
    "short Secret data": '{"apiVersion":"v1","kind":"Secret","data":{"password":"aHVudGVyMg=="}}',
    "quoted token": f'stratum up --join https://10.0.0.1:6443 --token "{TOKEN}"',
    "plain password": "password=hunter2",
}
LEAKS = ["aHVudGVyMg", TOKEN, "hunter2"]


def cri(second, text):
    return f"2026-01-01T00:00:{second:02d}.000000000Z stderr F {text}"


def etcd(second, level, msg, **extra):
    return cri(second, json.dumps({"level": level, "msg": msg, **extra}, separators=(",", ":")))


def instance(node, k, version, status, lines=()):
    cid = f"{k + 1:x}" * 64
    body = [etcd(k * 10, "info", "starting etcd server", **{"local-server-version": version}), *lines]
    out = [f"@@log {node} {cid}.{100 + k}", *("@@| " + x for x in body), f"@@endlog {node} {cid}.{100 + k} {len(body)}"]
    if status is not None:
        event = {"container_id": cid, "id": cid, "exit_status": status}
        out.append(f"@@exit {node} 2026-01-01 00:00:00 +0000 UTC k8s.io /tasks/exit {json.dumps(event)}")
    return out


def good(node="single"):
    return [instance(node, 0, OLD, 0), instance(node, 1, NEW, 0), instance(node, 2, OLD, None)]


class Publication(unittest.TestCase):
    def run_publish(self, instances=None, kind="single", rc="0", checks=None, extra=(), dumped=True, raw_extra=None):
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            (out / "raw").mkdir()
            nodes = ["single"] if kind == "single" else publish.HA_NODES
            instances = instances if instances is not None else [i for n in nodes for i in good(n)]
            checks = checks if checks is not None else {c: "ok" for c in publish.expected_checks(kind)}
            lines = [f"@@check {c} {s}" for c, s in checks.items()]
            lines += [x for i in instances for x in i] + list(extra)
            if dumped:
                lines += [f"@@dumped {n}" for n in nodes]
            (out / "raw" / "check.log").write_text("\n".join(lines) + "\n")
            if rc is not None:
                (out / "raw" / "rc").write_text(rc + "\n")
            for name, text in (raw_extra or {}).items():
                (out / "raw" / name).write_text(text)
            done = subprocess.run([sys.executable, "-I", str(HERE / "publish.py"), tmp, kind, OLD, NEW],
                                  capture_output=True, text=True, timeout=60)
            public = {p.name: p.read_text() for p in (out / "public").glob("*")}
            return done.returncode, done.stdout + done.stderr, public

    def assert_fails(self, needle, **kw):
        rc, printed, _ = self.run_publish(**kw)
        self.assertEqual(rc, 1, printed)
        self.assertIn(needle, printed)
        return printed

    def test_complete_runs_pass(self):
        for kind in ("single", "ha"):
            rc, printed, public = self.run_publish(kind=kind)
            self.assertEqual(rc, 0, printed)
            self.assertIn("verdict: PASS", public["results.txt"])

    def test_nothing_secret_is_published(self):
        noise = list(SECRETS.values())
        noisy = [x for s in noise for x in (
            etcd(1, "error", s), etcd(2, "warn", "apply request took too long", error=s),
            etcd(3, s, "apply request took too long"), cri(4, s), cri(5, "panic: " + s), cri(6, "fatal error: " + s),
            cri(7, "[signal " + s), cri(8, "SIGSEGV: " + s))]
        instances = [instance("single", 0, OLD, 0, noisy), *good()[1:]]
        hang = "\n".join(["elapsed 2700", *(f"ps single S {s}" for s in noise), *(f"stats single {s}" for s in noise),
                          *(f"container single {s}" for s in noise), *(f"dmesg {s}" for s in noise), *noise])
        # in harness output, in a check name, and in an exit event, on the failure and timeout paths
        extra = noise + [f"  FAIL  {s}" for s in noise] + ["@@check hunter2 FAIL", "@@exit single {" + noise[0]]
        rc, printed, public = self.run_publish(instances=instances, rc="124", extra=extra,
                                               raw_extra={"hang": hang, "host.txt": "\n".join(noise)})
        self.assertEqual(rc, 1)
        self.assertTrue(public["hang.txt"] and public["etcd-single.log"])
        for leak in LEAKS:
            for name, text in [*public.items(), ("job log", printed)]:
                self.assertNotIn(leak, text, name)

    def test_a_publisher_error_prints_no_input(self):
        with tempfile.TemporaryDirectory() as tmp:
            (pathlib.Path(tmp) / "raw" / "check.log").mkdir(parents=True)  # unreadable: a directory
            (pathlib.Path(tmp) / "raw" / "rc").mkdir()
            (pathlib.Path(tmp) / "public").write_text("hunter2")  # public/ cannot be created
            done = subprocess.run([sys.executable, "-I", str(HERE / "publish.py"), tmp, "single", OLD, NEW],
                                  capture_output=True, text=True, timeout=60)
            self.assertEqual(done.returncode, 1)
            self.assertIn("evidence missing, FileExistsError", done.stderr)
            self.assertNotIn(tmp, done.stderr)

    def test_crash_keeps_what_diagnoses_it(self):
        crash = [etcd(1, "panic", "failed to recover v3 backend from snapshot", error="hunter2"),
                 cri(2, "panic: failed to recover v3 backend from snapshot"),
                 cri(3, "[signal SIGSEGV: segmentation violation code=0x1 addr=0x0 pc=0x1234]")]
        rc, printed, public = self.run_publish(instances=[good()[0], instance("single", 1, NEW, 2, crash), good()[2]])
        self.assertEqual(rc, 1)
        self.assertIn("etcd crash or restart: single upgraded: exit status 2", printed)
        self.assertIn("evidence missing: 0", printed)
        for line in ("panic failed to recover v3 backend from snapshot",
                     "go panic: failed to recover v3 backend from snapshot",
                     "[signal SIGSEGV: segmentation violation"):
            self.assertIn(line, public["etcd-single.log"])

    def test_missing_instances(self):
        only_new = [instance("single", 1, NEW, 0)]  # the reviewer's example: no original, no rolled back
        printed = self.assert_fails("evidence missing: single: expected etcd 3.7.0, 3.7.3, 3.7.0; captured 3.7.3",
                                    instances=only_new)
        self.assertIn("etcd crash or restart: 0", printed)
        for k in range(3):
            self.assert_fails("evidence missing: single: expected", instances=good()[:k] + good()[k + 1:])
        ha = [i for n in publish.HA_NODES for i in good(n)]
        self.assert_fails("evidence missing: cp2: expected", kind="ha", instances=ha[:4] + ha[5:])

    def test_capture_gaps(self):
        self.assert_fails("evidence missing: single: no final capture", dumped=False)
        cut = good()
        cut[1] = cut[1][:-2]  # copy stopped before the end marker
        self.assert_fails("evidence missing: single: a captured log was cut off", instances=cut)
        self.assert_fails("evidence missing: single upgraded: no exit status",
                          instances=[good()[0], instance("single", 1, NEW, None), good()[2]])
        self.assert_fails("evidence missing: the test recorded no exit status", rc=None)

    def test_restarts_and_exits(self):
        self.assert_fails("etcd crash or restart: single original: exit status 137",
                          instances=[instance("single", 0, OLD, 137), *good()[1:]])
        self.assert_fails("etcd crash or restart: single rolled back: exited, status 0",
                          instances=[*good()[:2], instance("single", 2, OLD, 0)])
        self.assert_fails("etcd crash or restart: single: 4 etcd instances",
                          instances=[*good(), instance("single", 3, OLD, None)])

    def test_checks(self):
        ids = publish.expected_checks("single")
        self.assert_fails("check failed: upgraded-alarms", checks={c: "FAIL" if c == "upgraded-alarms" else "ok" for c in ids})
        self.assert_fails("1 checks not reached", checks={c: "ok" for c in ids if c != "rollback"})
        self.assert_fails("a check that is not on the list", extra=["@@check other FAIL"])
        self.assert_fails("check failed: the test exited 1", rc="1")
        self.assert_fails("check failed: the test timed out", rc="124")


if __name__ == "__main__":
    unittest.main()
