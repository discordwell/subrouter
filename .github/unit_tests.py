#!/usr/bin/env python3
"""CI's unit tests, in parts that run side by side, one job each (ops/PATCHES.md §145).

    unit_tests.py parts       print the parts as JSON, for the matrix in ci.yml
    unit_tests.py run PART    run one part

Every test is in exactly one part. A package too slow for one job is dealt out
by its own `go test -list`, the deploy script cases by TestDeployScripts, and
each module's other packages are one part, so a new package needs no entry.
"""
import json
import os
import pathlib
import re
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
SPLIT = {"internal/proxy": 3, "cmd/subrouter": 3}
DEPLOY_JOBS = 2


def parts():
    split = [f"{package} {i}/{jobs}" for package, jobs in SPLIT.items() for i in range(1, jobs + 1)]
    deploy = [f"deploy scripts {i}/{DEPLOY_JOBS}" for i in range(1, DEPLOY_JOBS + 1)]
    return split + ["other packages", "ops tools"] + deploy


def run(part):
    name, _, share = part.rpartition(" ")
    if name in SPLIT:
        run_share(name, *map(int, share.split("/")))
    elif part == "other packages":
        listed = capture("go", "list", "./...")
        go_test(*(p for p in listed if not p.endswith(tuple("/" + package for package in SPLIT))))
    elif part == "ops tools":
        go_test("-skip", "^TestDeployScripts$", "./...", module="ops")
        subprocess.run([sys.executable, "ops/bin/srq", "selftest"], cwd=ROOT, check=True)
    elif name == "deploy scripts":
        go_test("-run", "^TestDeployScripts$", "./deploy/tests", module="ops", DEPLOY_TESTS_SHARE=share)
    else:
        sys.exit(f"no part {part!r}; the parts are {parts()}")


def run_share(package, i, jobs):
    # The "Build and vet" job vets every package.
    listed = [n for n in capture("go", "test", "-vet=off", "-list", ".", "./" + package) if re.match("Test|Example|Fuzz", n)]
    share = listed[i - 1 :: jobs]
    ran = go_test("-vet=off", "-run", f"^({'|'.join(share)})$", "./" + package)
    if not share or sorted(ran) != sorted(share):
        fail("Tests left out", f"{package}: this share has {len(share)} tests and {len(ran)} ran")
    print(f"ran {len(ran)} of the {len(listed)} tests in {package}")


def go_test(*args, module=".", **env):
    """Runs go test and returns the top-level tests that ran. Exits when one fails, naming it.

    It prints what go test prints without -v: a line for each package, and all
    the output of a test that failed or never finished.
    """
    ran, failed = [], []
    output = {}  # of each running test, and under "" of each running package
    go = subprocess.Popen(
        ["go", "test", "-json", "-count=1", *args], cwd=ROOT / module, env={**os.environ, **env}, stdout=subprocess.PIPE, text=True
    )
    for line in go.stdout:
        if not line.startswith("{"):
            print(line, end="")
            continue
        event = json.loads(line)
        action, package, test = event["Action"], event.get("Package", ""), event.get("Test", "")
        if action in ("start", "run"):
            output[package, test] = []
            if test and "/" not in test:
                ran.append(test)
        elif action == "output":
            output.get((package, test), output[package, ""]).append(event["Output"])
        elif action == "build-output":
            print(event["Output"], end="")
        elif action in ("pass", "skip", "fail"):
            text = output.pop((package, test))
            if test and action == "fail":
                print(*text, sep="", end="")
                if not any(name.startswith(f"{package} {test}/") for name in failed):
                    failed.append(f"{package} {test}")
            elif action == "fail":
                for unfinished in [key for key in output if key[0] == package]:
                    print(*output.pop(unfinished), sep="", end="")
                    failed.append(f"{package} {unfinished[1]} (did not finish)")
                if not any(name.startswith(package + " ") for name in failed):
                    failed.append(f"{package} failed outside any test")
                print(*text, sep="", end="")
            elif not test:
                print(*text[-1:], sep="", end="")
    if go.wait() != 0:
        fail("Unit tests failed", "%0A".join(failed) or f"go test {' '.join(args)[:200]}")
    return ran


def fail(title, message):
    print(f"::error title={title}::{message}")
    sys.exit(1)


def capture(*command):
    done = subprocess.run(command, cwd=ROOT, stdout=subprocess.PIPE, text=True)
    if done.returncode != 0:
        print(done.stdout)
        fail("Unit tests failed", " ".join(command))
    return done.stdout.splitlines()


if __name__ == "__main__":
    match sys.argv[1:]:
        case ["parts"]:
            print(json.dumps(parts()))
        case ["run", part]:
            run(part)
        case _:
            sys.exit(__doc__)
