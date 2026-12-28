#!/usr/bin/env python3
"""Runs go test and fails on a test that was skipped for a reason.

go test hides skips, so a missing server would look like a pass. A skip
without a message is let through: a suite that checks itself ends its own
broken runs that way.

Usage: test.py [go test flags] <packages>
"""

import json
import re
import subprocess
import sys

# Skips that are right on every machine, by test name.
EXPECTED = {
    "TestLoadAppKeyChild",  # TestLoadAppKeyRace runs it as a process of its own.
}

# A line that a test printed itself, such as "    a_test.go:12: no server".
MESSAGE = re.compile(r"^\s+\S+\.go:\d+: ")

output, skipped, failed = {}, [], False
go = subprocess.Popen(["go", "test", "-json", *sys.argv[1:]], stdout=subprocess.PIPE, text=True)
for line in go.stdout:
    try:
        event = json.loads(line)
    except json.JSONDecodeError:
        print(line, end="")
        continue

    # Keep each test's lines until it ends; a build error has no test.
    package, test, action = event.get("Package", event.get("ImportPath", "")), event.get("Test", ""), event["Action"]
    lines = output.setdefault((package, test), [])
    if action in ("output", "build-output"):
        lines.append(event["Output"])
        continue
    if action not in ("pass", "fail", "skip", "build-fail"):
        continue

    # Print what failed, and one line for each package.
    if action in ("fail", "build-fail"):
        failed = True
        print("".join(lines), end="")
    elif not test:
        # go test writes the result line in pieces when it measures coverage.
        print("".join("".join(lines).splitlines(keepends=True)[-1:]), end="", flush=True)
    elif action == "skip" and test not in EXPECTED:
        why = [text.strip() for text in lines if MESSAGE.match(text)]
        if why:
            skipped.append(f"{package} {test}: {why[-1]}")
    del output[package, test]

code = go.wait()
for text in skipped:
    print("SKIPPED", text)
if code or failed or skipped:
    print(f"FAIL: go test exit code {code}, {len(skipped)} skipped tests")
    sys.exit(1)
