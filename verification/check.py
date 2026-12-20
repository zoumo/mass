"""Offline TLC checks and deterministic Go replays, run from the MASS root."""
import hashlib
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile

TLC_SHA256 = "936a262061c914694dfd669a543be24573c45d5aa0ff20a8b96b23d01e050e88"


def run(args, log, cwd=None, env=None):
    with log.open("w") as output:
        result = subprocess.run(args, cwd=cwd, stdout=output, stderr=subprocess.STDOUT,
                                timeout=300, check=False, env=env)
    return result.returncode, log.read_text()


def check_model(folder, jar, model, fault, expected):
    name = model.stem
    shutil.copy(model, folder / model.name)
    config = model.with_suffix(".cfg").read_text()
    if config.count('Fault = "none"') != 1:
        sys.exit("expected one Fault constant")
    (folder / f"{name}.cfg").write_text(config.replace('Fault = "none"', f'Fault = "{fault}"'))
    code, output = run(["java", "-XX:ActiveProcessorCount=2", "-XX:+UseParallelGC", "-Xmx512m", "-cp", str(jar),
                        "tlc2.TLC", "-workers", "1", "-fp", "0", "-seed", "1", name],
                       folder / "tlc.log", cwd=folder)
    if expected:
        passed = code != 0 and expected in output and "State 1:" in output
    else:
        passed = code == 0 and "Model checking completed. No error has been found." in output
    if not passed:
        sys.exit(output[-3000:])
    for line in output.splitlines():
        if line.startswith(("Error:", "State ")) or line[:1].isdigit() and "states generated," in line:
            print(line, flush=True)


def replay(folder, package, tests, mutation=None, label="Go"):
    args = ["go", "test", "-mod=readonly", "-race", "-count=1", "-v",
            "-run", "^(" + "|".join(tests) + ")$"]
    env = None
    if "componentintegration" in package:
        env = os.environ.copy()
        env["GOFLAGS"] = "-mod=mod"
    if mutation:
        source = Path(mutation.get("source_package", package), mutation["file"]).resolve()
        body = source.read_text()
        old = mutation["old"]
        if body.count(old) != 1:
            sys.exit(f"review mutation in {source}: expected one match")
        edited = folder / source.name
        edited.write_text(body.replace(old, mutation["new"]))
        overlay = folder / "overlay.json"
        overlay.write_text(json.dumps({"Replace": {str(source): str(edited)}}))
        args.append(f"-overlay={overlay}")
        # Process replays build Core in a child `go` invocation. GOFLAGS carries
        # the overlay through both the outer test build and those child builds.
        if "componentintegration" in package:
            if env is None:
                env = os.environ.copy()
            flags = env.get("GOFLAGS", "").strip()
            env["GOFLAGS"] = f"{flags} -overlay={overlay}".strip()
    code, output = run([*args, package], folder / "go.log", env=env)
    if mutation:
        passed = (code == 1 and mutation["message"] in output
                  and f"--- FAIL: {tests[0]} " in output and "DATA RACE" not in output)
    else:
        passed = code == 0 and all(f"--- PASS: {test} " in output for test in tests)
    if not passed:
        sys.exit(output[-3000:])
    print(f"{label}:", mutation["message"] if mutation else f"{len(tests)} passed", flush=True)


def load_replays(plan):
    if "replays" in plan:
        replays = plan["replays"]
        if not replays:
            sys.exit("replays must not be empty")
    else:
        replays = [{
            "name": "default",
            "package": plan["package"],
            "tests": plan["tests"],
        }]
    names = [replay["name"] for replay in replays]
    if len(set(names)) != len(names):
        sys.exit("replay names must be unique")
    for replay in replays:
        if not replay.get("name") or not replay.get("package") or not replay.get("tests"):
            sys.exit("each replay requires name, package and tests")
    selected = replays[0]["name"]
    for fault, mutation in plan["mutations"].items():
        selected = mutation.get("replay", replays[0]["name"])
        if selected not in names:
            sys.exit(f"{fault}: unknown replay {selected}")
    return replays


def replay_folder(results, replay, restored=False):
    single_default = replay["name"] == "default"
    if restored:
        return results / "restored" if single_default else results / "restored" / replay["name"]
    return results if single_default else results / replay["name"]


def main():
    if len(sys.argv) != 2:
        sys.exit("usage: python3 verification/check.py SCENARIO")
    scenario = Path("verification", sys.argv[1])
    plan = json.loads((scenario / "checks.json").read_text())
    jar = Path(os.environ["TLA2TOOLS"]).resolve()
    if hashlib.sha256(jar.read_bytes()).hexdigest() != TLC_SHA256:
        sys.exit("expected tla2tools.jar v1.7.4")
    os.environ.update(GOWORK="off", GOPROXY="off", GOTOOLCHAIN="local", GOMAXPROCS="2")
    results = Path(tempfile.mkdtemp(prefix=f"mass-{scenario.name}-")).resolve()
    print(results, flush=True)
    model = scenario / plan["model"]
    replays = load_replays(plan)
    by_name = {replay["name"]: replay for replay in replays}
    check_model(results, jar, model, "none", None)
    for item in replays:
        folder = replay_folder(results, item)
        folder.mkdir(parents=True, exist_ok=True)
        replay(folder, item["package"], item["tests"], label=f"Go[{item['name']}]")
    for fault, mutation in plan["mutations"].items():
        folder = results / fault
        folder.mkdir()
        print(fault, flush=True)
        check_model(folder, jar, model, fault, mutation["error"])
        item = by_name[mutation.get("replay", replays[0]["name"])]
        replay(folder, item["package"], [mutation["test"]], mutation,
               label=f"Go[{item['name']}]")
    for item in replays:
        folder = replay_folder(results, item, restored=True)
        folder.mkdir(parents=True, exist_ok=True)
        replay(folder, item["package"], item["tests"], label=f"Go[{item['name']}]")


if __name__ == "__main__":
    main()
