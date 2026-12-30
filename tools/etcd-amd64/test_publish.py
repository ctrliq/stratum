#!/usr/bin/env python3
"""Temporary: what the job must refuse to publish, and what it must refuse to pass."""
import importlib.util
import json
import os
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile
import unittest

HERE = pathlib.Path(__file__).resolve().parent
sys.dont_write_bytecode = True
spec = importlib.util.spec_from_file_location("publish", HERE / "publish.py")
publish = importlib.util.module_from_spec(spec)
spec.loader.exec_module(publish)

OLD, NEW = "3.7.0", "3.7.3"
TOKEN = "abcdef.0123456789abcdef"
SHUTDOWN = publish.SHUTDOWN_ERROR
# The two examples that survived the old redactor, and a few more.
SECRETS = {
    "short Secret data": '{"apiVersion":"v1","kind":"Secret","data":{"password":"aHVudGVyMg=="}}',
    "quoted token": f'stratum up --join https://10.0.0.1:6443 --token "{TOKEN}"',
    "plain password": "password=hunter2",
}
LEAKS = ["aHVudGVyMg", TOKEN, "hunter2"]
RECORD = "etcd crash or restart"


def when(second):
    return f"2026-01-01T00:00:{second:02d}.000000000Z"


def cri(second, text, tag="F", stream="stderr"):
    return f"{when(second)} {stream} {tag} {text}"


def etcd(second, level, msg, **extra):
    return cri(second, json.dumps({"level": level, "msg": msg, **extra}, separators=(",", ":")))


# containerd.log lines, in the form containerd 2.3.8 and 2.4.3 write them
def create(second, sandbox, cid=None, attempt=0):
    meta = 'name:\\"etcd\\"' + (f"  attempt:{attempt}" if attempt else "")
    what = f'for {meta} returns container id \\"{cid}\\"' if cid else f"for container {meta}"
    return f'time="{when(second)}" level=info msg="CreateContainer within sandbox \\"{sandbox}\\" {what}"'


def exited(second, cid, status):
    code = f"exit_status:{status}  " if status else ""
    return (f'time="{when(second)}" level=info msg="received container exit event container_id:\\"{cid}\\"  '
            f'id:\\"{cid}\\"  pid:5  {code}exited_at:{{seconds:1  nanos:2}}"')


class Container:
    def __init__(self, k, version, status, lines=(), attempt=0):
        self.cid, self.sandbox = f"{k + 1:x}" * 64, f"{k + 9:x}" * 64
        self.log = [etcd(k * 10, "info", "starting etcd server", **{"local-server-version": version}), *lines]
        self.record = [create(k * 10, self.sandbox, attempt=attempt), create(k * 10, self.sandbox, self.cid, attempt)]
        if status is not None:
            self.record.append(exited(k * 10 + 9, self.cid, status))
        self.running = status is None
        self.unterminated = False

    def dump(self, node):
        if self.log is None:
            return []
        name = f"{self.cid}.{int(self.cid[0], 16) + 100}"
        return [f"@@log {node} {name}", *("@@| " + x for x in self.log), f"@@endlog {node} {name} {len(self.log)}",
                *([f"@@unterminated {node} {name}"] if self.unterminated else [])]


def good():
    return [Container(0, OLD, 0), Container(1, NEW, 0), Container(2, OLD, None)]


def dump(node, containers, record=True, count=None):
    lines = [x for c in containers for x in c.dump(node)]
    if record:
        events = [f"@@ctrd {node} {x}" for c in containers for x in c.record]
        lines += events + [f"@@record {node} {len(events) if count is None else count}"]
    return lines + [f"@@running {node} {c.cid}" for c in containers if c.running] + [f"@@dumped {node}"]


class Publication(unittest.TestCase):
    def run_publish(self, containers=None, kind="single", rc="0", checks=None, extra=(), body=None, raw_extra=None,
                    **dump_args):
        with tempfile.TemporaryDirectory() as tmp:
            out = pathlib.Path(tmp)
            (out / "raw").mkdir()
            nodes = ["single"] if kind == "single" else publish.HA_NODES
            checks = checks if checks is not None else {c: "ok" for c in publish.expected_checks(kind)}
            lines = [f"@@check {c} {s}" for c, s in checks.items()] + list(extra)
            if body is None:
                body = [x for n in nodes for x in dump(n, good() if containers is None else containers, **dump_args)]
            (out / "raw" / "check.log").write_text("\n".join(lines + body) + "\n")
            if rc is not None:
                (out / "raw" / "rc").write_text(rc + "\n")
            for name, text in (raw_extra or {}).items():
                (out / "raw" / name).write_text(text)
            (out / "public").mkdir()
            (out / "public" / "hang.txt").write_text("left over: hunter2")
            done = subprocess.run([sys.executable, "-I", str(HERE / "publish.py"), tmp, kind, OLD, NEW],
                                  capture_output=True, text=True, timeout=60)
            public = {p.name: p.read_text() for p in (out / "public").glob("*")}
            return done.returncode, done.stdout + done.stderr, public

    def assert_fails(self, *needles, **kw):
        rc, printed, public = self.run_publish(**kw)
        self.assertEqual(rc, 1, printed)
        for needle in needles:
            self.assertIn(needle, printed)
        return printed

    def test_complete_runs_pass(self):
        for kind in ("single", "ha"):
            rc, printed, public = self.run_publish(kind=kind)
            self.assertEqual(rc, 0, printed)
            self.assertIn("verdict: PASS", public["results.txt"])
            self.assertNotIn("hang.txt", public)  # a file this run did not produce is not uploaded

    def test_nothing_secret_is_published(self):
        noise = list(SECRETS.values())
        noisy = [x for s in noise for x in (
            etcd(1, "error", s), etcd(2, "warn", "apply request took too long", error=s),
            etcd(3, s, "apply request took too long"), cri(4, s), cri(5, "panic: " + s), cri(6, "fatal error: " + s),
            cri(7, "[signal " + s), cri(8, "SIGSEGV: " + s), cri(9, "{" + s), s, cri(9, "panic: " + s, "P"))]
        containers = [Container(0, OLD, 0, noisy), *good()[1:]]
        containers[0].record += [s for s in noise] + [create(1, s, s) for s in noise] + ['name:\\"etcd\\" ' + noise[0]]
        hang = "\n".join(["elapsed 2700", *(f"ps single S {s}" for s in noise), *(f"stats single {s}" for s in noise),
                          *(f"container single {s}" for s in noise), *(f"dmesg {s}" for s in noise), *noise])
        # in harness output, in a check name, and beside the capture, on the failure and timeout paths
        extra = noise + [f"  FAIL  {s}" for s in noise] + ["@@check hunter2 FAIL", "@@running single " + noise[0]]
        rc, printed, public = self.run_publish(containers=containers, rc="124", extra=extra,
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
        rc, printed, public = self.run_publish(containers=[good()[0], Container(1, NEW, 2, crash), good()[2]])
        self.assertEqual(rc, 1)
        self.assertIn("etcd crash or restart: single: upgraded: exit status 2", printed)
        self.assertIn("evidence missing: 0", printed)
        for line in ("panic failed to recover v3 backend from snapshot",
                     "go panic: failed to recover v3 backend from snapshot",
                     "[signal SIGSEGV: segmentation violation"):
            self.assertIn(line, public["etcd-single.log"])

    def test_missing_instances(self):
        printed = self.assert_fails("evidence missing: single: expected etcd 3.7.0, 3.7.3, 3.7.0; saw 3.7.3",
                                    containers=[Container(1, NEW, 0)])  # no original, no rolled back
        self.assertIn("etcd crash or restart: 0", printed)
        for k in range(3):
            self.assert_fails("evidence missing: single: expected", containers=good()[:k] + good()[k + 1:])
        body = dump("cp1", good()) + dump("cp2", good()[:2]) + dump("cp3", good())
        self.assert_fails("evidence missing: cp2: expected", kind="ha", body=body)
        self.assert_fails("evidence missing: cp3: no final capture", kind="ha",
                          body=dump("cp1", good()) + dump("cp2", good()))

    def test_capture_gaps(self):
        self.assert_fails("evidence missing: single: no final capture", body=dump("single", good())[:-1])
        body = dump("single", good())
        del body[body.index(next(x for x in body if x.startswith("@@endlog")))]  # copy stopped early
        self.assert_fails("evidence missing: single: a captured log was cut off", body=body)
        self.assert_fails("evidence missing: single: upgraded: no exit status",
                          containers=[good()[0], Container(1, NEW, None), good()[2]])
        self.assert_fails("evidence missing: the test recorded no exit status", rc=None)

    def test_a_missing_middle_segment(self):
        body = dump("single", good())
        cid = good()[1].cid
        last = f"single {cid}.999"  # the first and last files of one log; the one between was never linked
        body[-1:-1] = [f"@@log {last}", "@@| " + etcd(19, "info", "later"), f"@@endlog {last} 1"]
        printed = self.assert_fails(f"evidence missing: single: the etcd log of container {cid[:12]} was rotated",
                                    body=body)
        self.assertIn("etcd crash or restart: 0", printed)

    def test_restarts_and_exits(self):
        self.assert_fails("etcd crash or restart: single: original: exit status 137",
                          containers=[Container(0, OLD, 137), *good()[1:]])
        self.assert_fails("etcd crash or restart: single: rolled back: exited, status 0",
                          containers=[*good()[:2], Container(2, OLD, 0)])
        self.assert_fails("etcd crash or restart: single: 4 etcd containers", containers=[*good(), Container(3, OLD, None)])

    # Gap: a container that was gone before its log could be linked.
    def test_containerd_record_is_the_list(self):
        short = Container(3, NEW, 2)
        short.log = None
        self.assert_fails("etcd crash or restart: single: 4 etcd containers", "no captured log", "exit status 2",
                          containers=[*good(), short])
        unseen = good()
        unseen[1].log = None
        self.assert_fails("no captured log", containers=unseen)
        self.assert_fails("etcd crash or restart: single: upgraded: restart number 1",
                          containers=[good()[0], Container(1, NEW, 0, attempt=1), good()[2]])
        unanswered = good()
        unanswered[1].record.append(create(15, "d" * 64))
        self.assert_fails("1 etcd container creations with no result", containers=unanswered)
        odd = good()
        odd[1].record.append('time="x" level=info msg="CreateContainer for name:\\"etcd\\" in a new form"')
        self.assert_fails("containerd records about etcd could not be read", containers=odd)

    # Gap: the record itself has a hole.
    def test_broken_record(self):
        needle = "containerd's log, the record of its containers, is not complete"
        self.assert_fails(needle, record=False)
        self.assert_fails(needle, count=1)
        erased = good()
        erased[1].record = []
        self.assert_fails("is not in containerd's record", containers=erased)
        stopped = good()
        stopped[2].running = False
        self.assert_fails("rolled back: not seen running when judged", containers=stopped)

    # Gap: the last record of a log was cut off.
    def test_cut_off_last_record(self):
        def with_tail(*tail, k=2, unterminated=False):
            containers = good()
            containers[k].log += list(tail)
            containers[k].unterminated = unterminated
            return containers

        needle = "rolled back: a log record is cut off or unreadable"
        for tail in (cri(25, "panic: tocomm", "P"), cri(25, "fatal error: conc", "P"),
                     cri(25, '{"level":"fatal","msg":"fai', "P"), cri(25, '{"level":"panic","ms')):
            printed = self.assert_fails(needle, "rolled back: 1 crash or inconsistency lines",
                                        containers=with_tail(tail))
        printed = self.assert_fails(needle, containers=with_tail(cri(25, '{"level":"in', "P")))
        self.assertIn("etcd crash or restart: 0", printed)
        self.assert_fails(needle, containers=with_tail(etcd(25, "info", "x"), unterminated=True))
        self.assert_fails(needle, containers=with_tail("not a log record"))
        # another stream's line must not complete the unfinished one
        self.assert_fails(needle, "crash or inconsistency lines", containers=with_tail(
            cri(25, "panic: tocomm", "P"), cri(26, "ordinary", stream="stdout")))

    def test_split_record_that_is_finished_passes(self):
        containers = good()
        containers[2].log += [cri(25, '{"level":"info",', "P"), cri(26, '"msg":"x"}')]
        rc, printed, _ = self.run_publish(containers=containers)
        self.assertEqual(rc, 0, printed)

    # Gap: the error every clean stop logs.
    def test_shutdown_error_needs_exit_status_0(self):
        said = [etcd(25, "error", SHUTDOWN)]
        rc, printed, _ = self.run_publish(containers=[Container(0, OLD, 0, said), *good()[1:]])
        self.assertEqual(rc, 0, printed)
        needle = "logged the shutdown error without a confirmed exit status 0"
        self.assert_fails(needle, containers=[*good()[:2], Container(2, OLD, None, said)])  # still running
        self.assert_fails(needle, containers=[good()[0], Container(1, NEW, None, said), good()[2]])
        self.assert_fails(needle, containers=[good()[0], Container(1, NEW, 1, said), good()[2]])
        cut = [cri(25, '{"level":"error","msg":"%s"' % SHUTDOWN, "P")]
        self.assert_fails(needle, containers=[*good()[:2], Container(2, OLD, None, cut)])

    def test_checks(self):
        ids = publish.expected_checks("single")
        self.assert_fails("check failed: upgraded-alarms", checks={c: "FAIL" if c == "upgraded-alarms" else "ok" for c in ids})
        self.assert_fails("1 checks not reached", checks={c: "ok" for c in ids if c != "rollback"})
        self.assert_fails("a check that is not on the list", extra=["@@check other FAIL"])
        self.assert_fails("check failed: the test exited 1", rc="1")
        self.assert_fails("check failed: the test timed out", rc="124")

    def test_what_a_node_dumps(self):
        """node-evidence.sh's own output, read by publish.py."""
        def run_dump(spoil=lambda root, kept: None):
            with tempfile.TemporaryDirectory() as tmp:
                root, kept = pathlib.Path(tmp) / "ske", pathlib.Path(tmp) / "kept"
                for d in (root / "log", root / "bin", kept):
                    d.mkdir(parents=True)
                containers = good()
                record = root / "log" / "containerd.log"
                record.write_text("".join(x + "\n" for x in ['time="t0" msg="starting containerd"', "password=hunter2",
                                                             *(x for c in containers for x in c.record)]))
                os.link(record, f"{record}.followed")
                (kept / "record.first").write_text('time="t0" msg="starting containerd"\n')
                for c in containers:
                    (kept / f"{c.cid}.7.log").write_text("".join(x + "\n" for x in c.log))
                (root / "bin" / "ctr").write_text(f"#!/bin/sh\necho 'TASK PID STATUS'\necho '{containers[2].cid} 5 RUNNING'\n"
                                                  f"echo '{containers[0].cid} 4 STOPPED'\n")
                (root / "bin" / "ctr").chmod(0o755)
                spoil(root, kept)
                env = {**os.environ, "SKE_ROOT": str(root), "ETCD_KEPT": str(kept), "ETCD_LOGS": str(pathlib.Path(tmp) / "logs")}
                done = subprocess.run(["bash", str(HERE / "node-evidence.sh"), "dump", "single"], capture_output=True,
                                      text=True, timeout=60, env=env)
                return done.stdout.split("\n")

        rc, printed, _ = self.run_publish(body=run_dump())
        self.assertEqual(rc, 0, printed)
        replaced = lambda root, kept: (kept / "record.first").write_text("another start\n")
        self.assert_fails("is not complete", body=run_dump(replaced))

        def another_file(root, kept):
            record = root / "log" / "containerd.log"
            text = record.read_text()
            record.unlink()
            record.write_text(text)  # same words, not the file watch linked
        self.assert_fails("is not complete", body=run_dump(another_file))

        def cut_last_line(root, kept):
            log = kept / f"{'3' * 64}.7.log"
            log.write_text(log.read_text() + cri(25, "panic: tocomm"))  # no newline
        self.assert_fails("a log record is cut off", "crash or inconsistency lines", body=run_dump(cut_last_line))

        def live_log(sibling=False, replaced=False):
            """The running container's log where kubelet keeps it, linked as watch links it."""
            def spoil(root, kept):
                cid = good()[2].cid
                pod, logs = kept.parent / "pod", kept.parent / "logs"
                pod.mkdir()
                logs.mkdir()
                (kept / f"{cid}.7.log").rename(pod / "0.log")
                os.link(pod / "0.log", kept / f"{cid}.{(pod / '0.log').stat().st_ino}.log")
                (logs / f"etcd-n_kube-system_etcd-{cid}.log").symlink_to(pod / "0.log")
                if sibling:
                    (pod / "0.log.20260101-000000.gz").write_text("x")
                if replaced:  # rotated, and the rotated file already gone
                    text = (pod / "0.log").read_text()
                    (pod / "0.log").unlink()
                    (pod / "0.log").write_text(text)
            return spoil

        rc, printed, _ = self.run_publish(body=run_dump(live_log()))
        self.assertEqual(rc, 0, printed)
        self.assert_fails("was rotated", body=run_dump(live_log(sibling=True)))
        self.assert_fails("was rotated", body=run_dump(live_log(replaced=True)))


class JobLog(unittest.TestCase):
    """Nothing the test or docker writes may reach the job log, traced or not."""

    def run_step(self, test_seconds, slow_docker=0, **env):
        with tempfile.TemporaryDirectory() as tmp:
            tmp = pathlib.Path(tmp)
            job, repo, bin_ = tmp / "job", tmp / "checkout", tmp / "bin"
            for d in (job, repo / "tools" / "inttest", repo / "dist", bin_):
                d.mkdir(parents=True)
            for name in ("step.sh", "run-etcd-upgrade.sh", "etcd-data.sh", "node-evidence.sh", "check-zz-etcd-upgrade.sh"):
                shutil.copy(HERE / name, job / name)
            stubs = {bin_ / "docker": f'#!/bin/sh\n[ "$1" != ps ] || sleep {slow_docker}\n'
                                      'echo MARKER-docker-stderr >&2\necho "MARKER-docker-$1"\n',
                     repo / "tools" / "inttest-run.sh":
                         f"#!/bin/sh\necho MARKER-test-stdout\necho MARKER-test-stderr >&2\n"
                         f"echo MARKER-summary >>\"${{GITHUB_STEP_SUMMARY:-/dev/null}}\"\nsleep {test_seconds}\n"
                         "echo MARKER-test-finished\n"}
            for path, text in stubs.items():
                path.write_text(text)
                path.chmod(0o755)
            (repo / "dist" / "stratum").write_text("x")
            env = {**os.environ, "PATH": f"{bin_}:{os.environ['PATH']}", "PREVIOUS": str(repo / "dist" / "stratum"),
                   "HEARTBEAT_SECONDS": "1", "SHELLOPTS": "xtrace", "GITHUB_STEP_SUMMARY": str(tmp / "summary"), **env}
            done = subprocess.run(["bash", "-x", str(job / "step.sh"), str(repo), "single", "v1", str(tmp / "out")],
                                  capture_output=True, text=True, timeout=120, env=env)
            summary = (tmp / "summary").read_text() if (tmp / "summary").exists() else ""
            raw = tmp / "out" / "raw"
            self.hang = (raw / "hang").read_text() if (raw / "hang").exists() else ""
            self.test_output = (raw / "check.log").read_text()
            return done.returncode, done.stdout + done.stderr + summary, (tmp / "out" / "wrapper.log").read_text()

    def test_output_stays_in_the_private_file(self):
        rc, printed, private = self.run_step(5)
        self.assertEqual(rc, 0, private)
        self.assertNotIn("MARKER", printed)
        self.assertIn("MARKER-docker-stderr", private)  # the stubs did run
        self.assertIn("MARKER-docker-exec", private)  # and the trace did show what they printed
        self.assertIn("heartbeat: ", printed)
        self.assertIn("test step exit status 0", printed)

    def test_output_stays_private_on_timeout(self):
        rc, printed, private = self.run_step(60, TEST_TIMEOUT="2")
        self.assertEqual(rc, 124, private)
        self.assertNotIn("MARKER", printed)
        self.assertIn("MARKER-docker-stderr", private)

    def test_a_test_that_finishes_just_past_the_deadline_is_a_timeout(self):
        # the test ends, with status 0, while the slow docker holds up both the sampling and the snapshot
        rc, printed, private = self.run_step(3, slow_docker=2, TEST_TIMEOUT="2")
        self.assertIn("MARKER-test-finished", self.test_output)
        self.assertEqual(rc, 124, private)
        self.assertIn("test step exit status 124", printed)
        self.assertTrue(self.hang.startswith("elapsed 2"), self.hang)

    def test_the_merge_has_both_parents(self):
        def git(repo, *args):
            env = {**os.environ, "GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_SYSTEM": os.devnull}
            return subprocess.run(["git", "-C", str(repo), "-c", "user.name=t", "-c", "user.email=t@invalid", *args],
                                  capture_output=True, text=True, timeout=60, check=True, env=env).stdout.strip()

        def merge(repo, first, second, config=os.devnull):
            git(repo, "checkout", "-q", "--detach", parents[0])
            env = {**os.environ, "GIT_CONFIG_GLOBAL": config, "GIT_CONFIG_SYSTEM": os.devnull}
            return subprocess.run(["bash", str(HERE / "merge.sh"), str(repo), first, second], capture_output=True,
                                  text=True, timeout=60, env=env)

        with tempfile.TemporaryDirectory() as tmp:
            repo = pathlib.Path(tmp)
            git(repo, "init", "-q", "-b", "main")
            lines = [f"{n}\n" for n in range(9)]
            (repo / "shared").write_text("".join(lines))
            git(repo, "add", "shared")
            git(repo, "commit", "-q", "-m", "base")
            base = git(repo, "rev-parse", "HEAD")
            parents = []
            # Both change the one file, so git has an auto-merge to report.
            for name, line in (("one", 0), ("two", 8)):
                git(repo, "checkout", "-q", "-b", name, base)
                (repo / "shared").write_text("".join([*lines[:line], f"{name}\n", *lines[line + 1:]]))
                git(repo, "add", "shared")
                git(repo, "commit", "-q", "-m", name)
                parents.append(git(repo, "rev-parse", "HEAD"))
            first, again = merge(repo, *parents), merge(repo, *parents)
            self.assertEqual(first.returncode, 0, first.stderr)
            self.assertRegex(first.stdout, r"\Acommit=[0-9a-f]{40}\ntree=[0-9a-f]{40}\n\Z")
            self.assertEqual(first.stdout, again.stdout)  # every job must get the commit that was built
            with tempfile.NamedTemporaryFile("w") as config:
                config.write("[merge]\n\tlog = true\n")
                config.flush()
                self.assertEqual(merge(repo, *parents, config=config.name).stdout, first.stdout)
            self.assertNotEqual(merge(repo, base, parents[1]).returncode, 0)  # not where the checkout is
            self.assertNotEqual(merge(repo, parents[0], "0" * 40).returncode, 0)  # no such second parent
            self.assertNotEqual(merge(repo, parents[0], base).returncode, 0)  # already contained: no merge

    def test_the_workflow_targets_are_complete(self):
        workflow = HERE.parents[1] / ".github" / "workflows" / "etcd-amd64-upgrade-test.yml"
        if not workflow.is_file():
            self.skipTest("no workflow beside these scripts")
        text = workflow.read_text()
        targets = json.loads(text.split("TARGETS: >-\n", 1)[1].split("\njobs:", 1)[0])
        used = set(re.findall(r"matrix\.target\.(\w+)", text))
        self.assertEqual(len({t["name"] for t in targets}), len(targets))
        for target in targets:
            self.assertEqual(set(target), used, target["name"])
            for key in ("first", "second", "commit", "tree"):
                self.assertRegex(target[key], r"\A[0-9a-f]{40}\Z", key)
            self.assertRegex(target["previous_sha"], r"\A[0-9a-f]{64}\Z")

    def test_the_workflow_runs_the_step(self):
        workflow = HERE.parents[1] / ".github" / "workflows" / "etcd-amd64-upgrade-test.yml"
        if not workflow.is_file():
            self.skipTest("no workflow beside these scripts")
        text = workflow.read_text()
        self.assertIn('run: harness/tools/etcd-amd64/step.sh src "$TOPOLOGY"', text)
        self.assertNotIn("etcd-amd64/run-etcd-upgrade.sh", text)


if __name__ == "__main__":
    unittest.main()
