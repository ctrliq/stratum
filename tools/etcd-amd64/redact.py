#!/usr/bin/env python3
"""Removes credentials from text on its way to a public log or artifact.

usage: redact.py < in > out        redact.py --self-test
"""
import re
import sys

HIDDEN = "[redacted]"
# A PEM block spread over lines is dropped to its END line; the cap stops a lost END eating the log.
PEM_MAX_LINES = 200
BEGIN = re.compile(r"-----BEGIN [A-Z0-9 ]+-----")
END = re.compile(r"-----END [A-Z0-9 ]+-----")

RULES = [(re.compile(p), r) for p, r in (
    # kubeadm-format bootstrap token: id.secret
    (r"(?<![A-Za-z0-9._-])[a-z0-9]{6}\.[a-z0-9]{16}(?![A-Za-z0-9])", HIDDEN),
    (r"(--token[= ]+)[^\s\"']+", r"\1" + HIDDEN),
    (r"(?i)(certificate[-_ ]?key[\"']?\s*[:= ]\s*[\"']?)[0-9a-f]{32,}", r"\1" + HIDDEN),
    (r"((?:client-key-data|client-certificate-data|certificate-authority-data|token)[\"']?\s*[:=]\s*[\"']?)"
     r"[A-Za-z0-9+/=._-]{16,}", r"\1" + HIDDEN),
    (r"eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]+", HIDDEN),
    (r"gh[pousr]_[A-Za-z0-9]{20,}|github_pat_[A-Za-z0-9_]{20,}", HIDDEN),
    (r"(?i)(authorization[\"']?\s*[:=]\s*[\"']?(?:bearer|basic|token)?\s*|bearer\s+)[A-Za-z0-9+/=._-]{8,}",
     r"\1" + HIDDEN),
    # A Secret's contents, as YAML flow or JSON.
    (r"(stringData[\"']?\s*:\s*\{)[^}]*(\})", r"\1" + HIDDEN + r"\2"),
    # Anything else long enough to be an encoded key or kubeconfig; sha256 digests are shorter.
    (r"[A-Za-z0-9+/]{100,}={0,2}", HIDDEN),
)]


def redact(lines):
    pem = 0
    for line in lines:
        if pem:
            pem = 0 if END.search(line) or pem >= PEM_MAX_LINES else pem + 1
            continue
        # A key escaped into one line, as inside a JSON log field.
        line = re.sub(BEGIN.pattern + r".*?" + END.pattern, HIDDEN, line)
        opened = BEGIN.search(line)
        if opened:
            line = line[:opened.start()] + HIDDEN + " PEM block\n"
            pem = 1
        for rule, repl in RULES:
            line = rule.sub(repl, line)
        yield line


def self_test():
    secret = "S3CR3Tvalue"
    hexkey = "ab12" * 16
    token = "abcdef.0123456789abcdef"
    hidden = [
        (f"kubeadm token {token} created", token),
        (f"stratum up --join https://x:6443 --token {secret} --x", secret),
        (f"--certificate-key {hexkey}", hexkey),
        (f"certificate key: {hexkey}", hexkey),
        (f"    client-key-data: {secret * 3}", secret),
        (f'"token":"{secret * 3}"', secret),
        (f"eyJ{secret}.{secret}.{secret}", secret),
        (f"ghs_{'a1' * 18}", "a1a1a1"),
        (f"Authorization: Bearer {secret}", secret),
        (f"stringData: {{value: \"{secret}\"}}", secret),
        ("x " + "QUJD" * 40, "QUJDQUJD"),
        (f'"k":"-----BEGIN PRIVATE KEY-----\\n{secret}\\n-----END PRIVATE KEY-----"', secret),
    ]
    for text, leak in hidden:
        out = "".join(redact([text + "\n"]))
        assert leak not in out, f"leaked: {text!r} -> {out!r}"
    block = ["a\n", "-----BEGIN EC PRIVATE KEY-----\n", secret + "\n", "-----END EC PRIVATE KEY-----\n", "b\n"]
    out = "".join(redact(block))
    assert secret not in out and out.startswith("a\n") and out.endswith("b\n"), out
    kept = [
        "  ok    cp1 runs this build (" + hexkey + ")\n",
        "image ghcr.io/ctrliq/stratum/etcd:3.7.3-0@sha256:" + hexkey + "\n",
        '2026-01-01T00:00:00Z stderr F {"level":"info","member-id":"8e9e05c52164694d"}\n',
        "--discovery-token-ca-cert-hash sha256:" + hexkey + " --certificate-key-file /var/lib/stratum/pki/key\n",
        "before: 3.7.0/3.7.0,3.7.0/3.7.0, image ghcr.io/ctrliq/stratum/etcd:3.7.0-0\n",
    ]
    assert list(redact(kept)) == kept, list(redact(kept))
    print(f"redact self-test ok: {len(hidden) + 1} secrets hidden, {len(kept)} ordinary lines unchanged")


if __name__ == "__main__":
    if sys.argv[1:] == ["--self-test"]:
        self_test()
    else:
        # readline, not iteration over sys.stdin: a hung test's last lines must not sit in a buffer.
        raw = iter(sys.stdin.buffer.readline, b"")
        for out in redact(line.decode("utf-8", "replace") for line in raw):
            sys.stdout.write(out)
            sys.stdout.flush()
