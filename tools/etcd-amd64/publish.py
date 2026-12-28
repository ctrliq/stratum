#!/usr/bin/env python3
"""Temporary: turns what run-etcd-upgrade.sh saved on the runner into the files to publish, and
gives the verdict.

Nothing from the run is copied through. Every published line is built here from fixed words,
numbers, and values that match a strict pattern or a fixed list; anything else is only counted.

usage: publish.py <outdir> <single|ha> <old etcd version> <new etcd version>
"""
import json
import pathlib
import re
import sys
from collections import Counter

HA_NODES = ["cp1", "cp2", "cp3"]
STAGES = ["original", "upgraded", "rolled back"]
UNKNOWN = "[unrecognised message]"
MISSING, CRASH, FAILED = "evidence missing", "etcd crash or restart", "check failed"

TS = r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d(?:\.\d+)?(?:Z|[+-]\d\d:\d\d)"
CRI = re.compile(rf"({TS}) (stdout|stderr) ([FP]) (.*)", re.S)
VERSION = re.compile(r'"(?:etcd-version|local-server-version)":"(\d{1,3}\.\d{1,3}\.\d{1,3})"')
# containerd's own log lines: the list of record for etcd containers.
CTRD = re.compile(r"@@ctrd (single|cp[123]) (.*)")
CREATE = re.compile(
    rf'time="({TS})" level=info msg="CreateContainer within sandbox \\"([0-9a-f]{{64}})\\" for (?:container )?'
    r'name:\\"etcd\\"(?: +attempt:(\d+))?(?: returns container id \\"([0-9a-f]{64})\\")?"')
CTRD_EXIT = re.compile(
    rf'time="{TS}" level=info msg="received container exit event container_id:\\"([0-9a-f]{{64}})\\" +'
    r'id:\\"\1\\" +(?:pid:\d+ +)?(?:exit_status:(\d+) +)?exited_at:')
RECORD = re.compile(r"@@record (single|cp[123]) (\d+)")
RUNNING = re.compile(r"@@running (single|cp[123]) ([0-9a-f]{64})")
UNTERMINATED = re.compile(r"@@unterminated (single|cp[123]) ([0-9a-f]{64})\.(\d+)")
ROTATED = re.compile(r"@@rotated (single|cp[123]) ([0-9a-f]{64})")
# Logged at error level by every clean stop, so it is tolerated only with a confirmed exit status 0.
SHUTDOWN_ERROR = "setting up serving from embedded etcd failed."
# The start of a record that was cut off, when it still shows a crash.
CRASH_START = re.compile(
    r'\{"level":"(?:panic|fatal)"|panic: |fatal error: |\[signal |SIG[A-Z]|unexpected fault address|.*found data inconsistency')
CHECK = re.compile(r"@@check ([a-z0-9-]+) (ok|FAIL)")
LOG = re.compile(r"@@log (single|cp[123]) ([0-9a-f]{64})\.(\d+)")
ENDLOG = re.compile(r"@@endlog (single|cp[123]) ([0-9a-f]{64})\.(\d+) (\d+)")
DUMPED = re.compile(r"@@dumped (single|cp[123])")

LEVELS = {"debug", "info", "warn", "error", "dpanic", "panic", "fatal"}
RUNTIME_PANIC = re.compile(
    r"runtime error: (?:invalid memory address or nil pointer dereference|integer divide by zero"
    r"|index out of range \[-?\d+\](?: with length \d+)?"
    r"|slice bounds out of range \[\d*:?\d*:?\d*\](?: with (?:length|capacity) \d+)?)")
RUNTIME_FATAL = re.compile(
    r"concurrent map (?:writes|read and map write|iteration and map write)|all goroutines are asleep - deadlock!"
    r"|unexpected signal during runtime execution|(?:runtime: )?out of memory|stack overflow"
    r"|sync: (?:Unlock|RUnlock) of unlocked (?:RW)?[Mm]utex|fault|found bad pointer in Go heap"
    r"(?: \(incorrect use of unsafe or cgo\?\))?")
SIGNALS = r"(?:segmentation violation|bus error|floating point exception|illegal instruction|aborted|abort|trace/breakpoint trap|killed|terminated|quit)"
SIGNAL_LINE = re.compile(
    rf"\[signal SIG[A-Z]+: {SIGNALS}(?: code=0x[0-9a-f]+)?(?: addr=0x[0-9a-f]+)?(?: pc=0x[0-9a-f]+)?\]"
    rf"|SIG[A-Z]+: {SIGNALS}|unexpected fault address 0x[0-9a-f]+")
PROCESSES = {"etcd", "etcdctl", "kube-apiserver", "kube-controller", "kube-scheduler", "kubelet", "kubectl",
             "containerd", "containerd-shim", "runc", "stratum", "bash", "sh", "sleep", "kube-vip", "cilium-agent"}


def known_messages():
    exact, patterns = set(), []
    for line in (pathlib.Path(__file__).parent / "known-messages.txt").read_text().split("\n"):
        if not line or line.startswith("# "):
            continue
        if "%" in line:
            patterns.append(re.escape(line).replace("%d", "[0-9a-f]+").replace("%x", "[0-9a-f]+"))
        else:
            exact.add(line)
    numbered = re.compile("|".join(patterns) or r"(?!)")
    return lambda msg: isinstance(msg, str) and (msg in exact or bool(numbered.fullmatch(msg)))


def describe(text, known):
    """(kind, level, publishable message) for one log line; kind is crash, notable, quiet or unknown."""
    inconsistent = "found data inconsistency" in text
    try:
        obj = json.loads(text)
    except ValueError:
        obj = None
    if isinstance(obj, dict) and isinstance(obj.get("level"), str) and obj["level"] in LEVELS:
        level, msg = obj["level"], obj.get("msg")
        safe = msg if known(msg) else UNKNOWN
        if inconsistent:
            return "crash", level, "found data inconsistency"
        if level in ("panic", "fatal"):
            return "crash", level, safe
        return ("notable" if level in ("warn", "error", "dpanic") else "quiet"), level, safe
    for prefix, pattern in (("panic: ", RUNTIME_PANIC), ("fatal error: ", RUNTIME_FATAL)):
        if text.startswith(prefix):
            rest = text[len(prefix):]
            return "crash", "go", prefix + (rest if pattern.fullmatch(rest) or known(rest) else UNKNOWN)
    if SIGNAL_LINE.fullmatch(text):
        return "crash", "go", text
    if text.startswith(("[signal ", "SIG", "unexpected fault address")):
        return "crash", "go", "[unrecognised signal line]"
    if inconsistent:
        return "crash", "go", "found data inconsistency"
    return "unknown", None, None


class Evidence:
    def __init__(self):
        self.checks, self.logs, self.dumped, self.cut, self.unterminated = {}, {}, set(), set(), set()
        self.records, self.seen_records, self.running, self.rotated = {}, set(), set(), set()

    def read(self, path):
        if not path.is_file():
            return
        open_key, body, counted = None, [], Counter()
        # split("\n"), not splitlines(): a log line may hold other separators.
        for line in path.read_bytes().decode("utf-8", "replace").split("\n"):
            if open_key:
                if line.startswith("@@| "):
                    body.append(line[4:])
                    continue
                end = ENDLOG.fullmatch(line)
                if end and end.group(1, 2, 3) == open_key and int(end.group(4)) == len(body):
                    if len(body) >= len(self.logs.get(open_key, [])):
                        self.logs[open_key] = body
                else:
                    self.cut.add(open_key)
                open_key = None
                if end:
                    continue
            if m := LOG.fullmatch(line):
                open_key, body = m.group(1, 2, 3), []
            elif m := CTRD.fullmatch(line):
                self.records.setdefault(m[1], set()).add(m[2])
                counted[m[1]] += 1
            elif (m := RECORD.fullmatch(line)) and int(m[2]) == counted[m[1]]:
                self.seen_records.add(m[1])
                counted[m[1]] = 0
            elif m := UNTERMINATED.fullmatch(line):
                self.unterminated.add(m.group(1, 2, 3))
            elif m := ROTATED.fullmatch(line):
                self.rotated.add((m[1], m[2]))
            elif m := RUNNING.fullmatch(line):
                self.running.add((m[1], m[2]))
            elif m := CHECK.fullmatch(line):
                self.checks.setdefault(m.group(1), set()).add(m.group(2))
            elif m := DUMPED.fullmatch(line):
                self.dumped.add(m.group(1))
        if open_key:
            self.cut.add(open_key)

    def containers(self, node):
        """containerd's account of a node: etcd containers oldest first, exit statuses, gaps."""
        asked, created, exits, unread = set(), {}, {}, 0
        for line in self.records.get(node, ()):
            if m := CREATE.match(line):
                when, sandbox, attempt, cid = m.groups()
                key = sandbox, int(attempt or 0)
                if cid:
                    created[cid] = when, key
                else:
                    asked.add(key)
            elif m := CTRD_EXIT.match(line):
                exits.setdefault(m[1], set()).add(int(m[2] or 0))
            elif 'name:\\"etcd\\"' in line:
                unread += 1
        order = sorted(created, key=lambda cid: created[cid][0])
        found = [{"cid": cid, "created": created[cid][0], "attempt": created[cid][1][1]} for cid in order]
        return found, exits, len(asked - {key for _, key in created.values()}), unread

    def log(self, node, cid, known):
        """What one container's captured log says."""
        parts = sorted(((lines, (n, c, ino) in self.unterminated)
                        for (n, c, ino), lines in self.logs.items() if (n, c) == (node, cid) and lines),
                       key=lambda p: p[0][0])
        got = {"captured": bool(parts), "version": None, "lines": [], "count": Counter(),
               "broken": False, "shutdown_error": False}
        count, partial = got["count"], {}

        def cut_off(when, text):
            got["broken"] = True
            got["shutdown_error"] |= SHUTDOWN_ERROR in text
            if CRASH_START.match(text):
                count["crash"] += 1
                got["lines"].append(f"{when} cut-off record of a crash")

        for lines, unterminated in parts:
            for k, raw in enumerate(lines):
                m = CRI.fullmatch(raw)
                if not m:
                    cut_off("unknown-time", raw)
                    continue
                when, stream, tag, text = m.groups()
                if tag == "P" or unterminated and k == len(lines) - 1:
                    partial[stream] = when, partial.get(stream, (None, ""))[1] + text
                    continue
                text = partial.pop(stream, (None, ""))[1] + text
                if not got["version"] and (v := VERSION.search(text)):
                    got["version"] = v.group(1)
                got["shutdown_error"] |= SHUTDOWN_ERROR in text
                kind, level, msg = describe(text, known)
                if kind == "unknown" and text.startswith("{"):
                    cut_off(when, text)  # etcd's own lines are whole JSON objects
                    continue
                count[kind] += 1
                if kind in ("crash", "notable"):
                    count["unrecognised messages"] += msg.endswith(UNKNOWN)
                    got["lines"].append(f"{when} {level} {msg}")
        for when, text in partial.values():
            cut_off(when, text)
        return got


def expected_checks(kind):
    if kind == "single":
        return ("previous-etcd previous-running-single set-a-written upgrade upgraded-binary upgraded-etcd "
                "upgraded-running-single upgraded-data-a set-b-written upgraded-alarms rollback-dry-run rollback "
                "rolled-back-binary rolled-back-etcd rolled-back-data-a rolled-back-data-b set-c-written "
                "rolled-back-alarms rolled-back-running-single").split()

    def each(name):
        return [f"{name}-{n}" for n in HA_NODES]

    ids = ["previous-etcd", *each("previous-running"), "set-a-written", *each("previous-data-a"), "previous-hash",
           "upgrade", *each("upgraded-binary"), "upgraded-etcd", *each("upgraded-running"), *each("upgraded-data-a"),
           "upgraded-hash", "set-b-written", "upgraded-alarms"]
    for i, node in enumerate(HA_NODES, 1):
        ids += [f"rollback-{node}", f"rolled-back-binary-{node}", *each(f"rollback{i}-data-a"),
                *each(f"rollback{i}-data-b"), f"rollback{i}-hash"]
    return ids + ["rolled-back-etcd", "set-c-written", *each("final-data-c"), "final-hash", "rolled-back-alarms",
                  *each("rolled-back-running")]


def node_report(node, evidence, old, new, known, problems):
    def problem(label, text):
        problems.append((label, f"{node}: {text}"))

    containers, exits, unanswered, unread = evidence.containers(node)
    logs = [evidence.log(node, c["cid"], known) for c in containers]
    seen = [log["version"] or "unknown" for log in logs]
    complete = seen == [old, new, old]
    if node not in evidence.dumped:
        problem(MISSING, "no final capture")
    if node not in evidence.seen_records:
        problem(MISSING, "containerd's log, the record of its containers, is not complete")
    if unanswered:
        problem(MISSING, f"{unanswered} etcd container creations with no result")
    if unread:
        problem(MISSING, f"{unread} containerd records about etcd could not be read")
    if any(k[0] == node and k not in evidence.logs for k in evidence.cut):
        problem(MISSING, "a captured log was cut off")
    # A second file for one container is a rotation too; a segment between the two may be gone.
    files = Counter(c for n, c, _ in evidence.logs if n == node)
    for cid in sorted({c for c, k in files.items() if k > 1} | {c for n, c in evidence.rotated if n == node}):
        problem(MISSING, f"the etcd log of container {cid[:12]} was rotated")
    listed = {c["cid"] for c in containers}
    for cid in sorted({c for n, c, _ in evidence.logs if n == node} - listed):
        problem(MISSING, f"a captured etcd log, container {cid[:12]}, is not in containerd's record")
        if evidence.log(node, cid, known)["count"]["crash"]:
            problem(CRASH, f"crash lines in container {cid[:12]}")
    if len(containers) > 3:
        problem(CRASH, f"{len(containers)} etcd containers, expected 3")
    elif not complete:
        problem(MISSING, f"expected etcd {old}, {new}, {old}; saw {', '.join(seen) or 'none'}")

    report, out = [], []
    for k, (container, log) in enumerate(zip(containers, logs)):
        name = STAGES[k] if complete else f"instance {k + 1}"
        cid, count = container["cid"], log["count"]
        statuses = exits.get(cid, set())
        final = complete and k == 2
        running = (node, cid) in evidence.running
        if container["attempt"]:
            problem(CRASH, f"{name}: restart number {container['attempt']}")
        if not log["captured"]:
            problem(MISSING, f"{name}: no captured log")
        if log["broken"]:
            problem(MISSING, f"{name}: a log record is cut off or unreadable")
        if count["crash"]:
            problem(CRASH, f"{name}: {count['crash']} crash or inconsistency lines")
        for status in sorted(statuses - {0}):
            problem(CRASH, f"{name}: exit status {status}")
        if final and statuses == {0}:
            problem(CRASH, f"{name}: exited, status 0")
        if not statuses and k < len(containers) - 1:
            problem(MISSING, f"{name}: no exit status")
        if final and not running:
            problem(MISSING, f"{name}: not seen running when judged")
        if log["shutdown_error"] and statuses != {0}:
            problem(CRASH if statuses or final else MISSING,
                    f"{name}: logged the shutdown error without a confirmed exit status 0")
        state = ", ".join(map(str, sorted(statuses))) or ("none, running" if running else "none")
        header = (f"{node} {name}: etcd {seen[k]}, created {container['created']}, container {cid[:12]}, "
                  f"exit status {state}")
        report.append(f"{header}, crash lines {count['crash']}, warn or error {count['notable']}, "
                      f"unrecognised messages {count['unrecognised messages']}, "
                      f"unrecognised lines {count['unknown']}, info lines {count['quiet']}")
        out += [f"===== {header} =====", *log["lines"]]
    return report, out


def hang_report(lines):
    out, procs, other = [], Counter(), Counter()
    for line in lines:
        if m := re.fullmatch(r"elapsed (\d+)", line):
            out.append(f"no result after {m[1]}s")
        elif m := re.fullmatch(r"container (single|cp[123]) (created|running|paused|restarting|removing|exited|dead)", line):
            out.append(f"{m[1]}: container {m[2]}")
        elif m := re.fullmatch(r"stats (single|cp[123]) (\d+(?:\.\d+)?%) (\d+(?:\.\d+)?[KMG]iB) / (\d+(?:\.\d+)?[KMG]iB)", line):
            out.append(f"{m[1]}: cpu {m[2]}, memory {m[3]} of {m[4]}")
        elif m := re.fullmatch(r"ps (single|cp[123]) ([A-Z])\S* +(\S+)\s*", line):
            procs[m[1], m[3] if m[3] in PROCESSES else "other", m[2]] += 1
        elif line.startswith("dmesg "):
            other["kernel out-of-memory lines" if re.search(r"(?i)out of memory|oom-kill|killed process", line)
                  else "kernel hung-task lines"] += 1
        elif line:
            other["other lines"] += 1
    out += [f"{n}: {c} x {name} in state {state}" for (n, name, state), c in sorted(procs.items())]
    return out + [f"{name}: {c}" for name, c in sorted(other.items())]


def read_lines(path):
    return path.read_bytes().decode("utf-8", "replace").split("\n") if path.is_file() else []


def main(argv):
    if len(argv) != 4 or argv[1] not in ("single", "ha") or not all(re.fullmatch(r"\d+\.\d+\.\d+", v) for v in argv[2:]):
        sys.exit(__doc__.strip().split("\n")[-1])
    out, kind, old, new = pathlib.Path(argv[0]), argv[1], argv[2], argv[3]
    raw, public = out / "raw", out / "public"
    public.mkdir(parents=True, exist_ok=True)
    # Only files written below, from this run, may be uploaded beside the workflow's run-info.txt.
    for stale in [*public.glob("etcd-*"), *(public / n for n in ("results.txt", "host.txt", "hang.txt"))]:
        stale.unlink(missing_ok=True)
    known = known_messages()
    evidence = Evidence()
    evidence.read(raw / "check.log")
    evidence.read(raw / "evidence-hang")

    problems = []
    rc = "".join(read_lines(raw / "rc")).strip()
    if not re.fullmatch(r"\d{1,3}", rc):
        rc = None
        problems.append((MISSING, "the test recorded no exit status"))
    elif rc == "124":
        problems.append((FAILED, "the test timed out"))
    elif rc != "0":
        problems.append((FAILED, f"the test exited {rc}"))

    checks, expected = [], expected_checks(kind)
    for cid in expected:
        said = evidence.checks.get(cid, set())
        state = "FAILED" if "FAIL" in said else "ok" if "ok" in said else "not reached"
        checks.append(f"{state:<12}{cid}")
        if state == "FAILED":
            problems.append((FAILED, cid))
    not_reached = sum(c.startswith("not reached") for c in checks)
    if not_reached:
        problems.append((FAILED, f"{not_reached} checks not reached"))
    if any("FAIL" in said for cid, said in evidence.checks.items() if cid not in expected):
        problems.append((FAILED, "a check that is not on the list"))

    report = []
    for node in (["single"] if kind == "single" else HA_NODES):
        lines, log = node_report(node, evidence, old, new, known, problems)
        report += lines
        (public / f"etcd-{node}.log").write_text("".join(line + "\n" for line in log))

    samples = [line for line in read_lines(raw / "host.txt") if re.fullmatch(r"\d+ \d+ \d+", line)]
    (public / "host.txt").write_text("".join(line + "\n" for line in samples))
    if samples:
        columns = [[int(x) for x in line.split()] for line in samples]
        report.append(f"lowest MemAvailable {min(c[0] for c in columns) / 1048576:.1f} GiB; docker disk used grew "
                      f"{(max(c[1] for c in columns) - columns[0][1]) / 1048576:.1f} GiB")
    if (raw / "hang").is_file():
        (public / "hang.txt").write_text("".join(line + "\n" for line in hang_report(read_lines(raw / "hang"))))

    count = Counter(label for label, _ in problems)
    result = [f"verdict: {'FAIL' if problems else 'PASS'}",
              f"test exit status: {rc if rc is not None else 'none'}",
              f"checks: {sum(c.startswith('ok ') for c in checks)} ok of {len(expected)}, {not_reached} not reached",
              f"{CRASH}: {count[CRASH]}", f"{MISSING}: {count[MISSING]}", f"{FAILED}: {count[FAILED]}",
              *(f"- {label}: {text}" for label, text in problems), "", *checks]
    (public / "results.txt").write_text("\n".join(result) + "\n")
    (public / "etcd-report.txt").write_text("\n".join(report) + "\n")
    print("\n".join(result + [""] + report))
    return 1 if problems else 0


if __name__ == "__main__":
    try:
        sys.exit(main(sys.argv[1:]))
    except Exception as e:  # the message and source line could quote raw output, so neither is printed
        tb = e.__traceback__
        while tb.tb_next:
            tb = tb.tb_next
        sys.exit(f"publish.py stopped: {MISSING}, {type(e).__name__} at line {tb.tb_lineno}")
