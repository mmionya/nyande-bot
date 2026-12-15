#!/usr/bin/env python3
"""Install pinned local scanners and check code, dependencies, and secrets."""

import argparse
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys


ROOT = Path(__file__).resolve().parent.parent
TOOLS_DIR = ROOT / ".tools" / "security"
TOOLS = {
    "govulncheck": ("golang.org/x/vuln/cmd/govulncheck", "golang.org/x/vuln", "v1.10.0"),
    "gosec": ("github.com/securego/gosec/v2/cmd/gosec", "github.com/securego/gosec/v2", "v2.30.0"),
    "gitleaks": ("github.com/zricethezav/gitleaks/v8", "github.com/zricethezav/gitleaks/v8", "v8.30.1"),
}


def installed_matches(go, binary, spec, goenv):
    if not binary.is_file():
        return False
    result = subprocess.run(
        [go, "version", "-m", str(binary)], cwd=ROOT,
        capture_output=True, text=True, encoding="utf-8", errors="replace",
    )
    lines = result.stdout.splitlines()
    if result.returncode or not lines or lines[0].split()[-1] != goenv["GOVERSION"]:
        return False
    fields = [line.split() for line in lines[1:]]
    package, module, version = spec
    return (
        ["path", package] in fields
        and any(row[:3] == ["mod", module, version] for row in fields)
        and ["build", "GOOS=" + goenv["GOHOSTOS"]] in fields
        and ["build", "GOARCH=" + goenv["GOHOSTARCH"]] in fields
    )


def run(command, env, log, output=None, source=None):
    """Keep scanner output (which can include source snippets) out of the console."""
    with log.open("ab") as errors:
        try:
            if output is not None:
                with output.open("wb") as stdout:
                    return subprocess.run(
                        command, cwd=ROOT, env=env, stdout=stdout, stderr=errors,
                    ).returncode
            if source is not None:
                with source.open("rb") as stdin:
                    return subprocess.run(
                        command, cwd=ROOT, env=env, stdin=stdin,
                        stdout=errors, stderr=errors,
                    ).returncode
            return subprocess.run(
                command, cwd=ROOT, env=env, stdout=errors, stderr=errors,
            ).returncode
        except OSError as exc:
            errors.write(("Could not start command: " + str(exc) + "\n").encode("utf-8"))
            return 2


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--install-only", action="store_true", help="install and verify scanners without scanning")
    parser.add_argument("--goos", choices=("linux", "windows", "darwin"), help="Go target OS (default: host OS); uses host architecture and CGO_ENABLED=0")
    args = parser.parse_args()
    go = shutil.which("go")
    if go is None:
        print("Go is required. Install the Go version specified in go.mod.", file=sys.stderr)
        return 2
    result = subprocess.run(
        [go, "env", "-json", "GOHOSTOS", "GOHOSTARCH", "GOVERSION"], cwd=ROOT,
        capture_output=True, text=True, encoding="utf-8", errors="replace",
    )
    if result.returncode:
        print("Unable to read the Go environment. Check `go version` in this repository.", file=sys.stderr)
        return 2
    goenv = json.loads(result.stdout)
    target = args.goos or goenv["GOHOSTOS"]
    reports = ROOT / "security-reports" / target
    reports.mkdir(parents=True, exist_ok=True)
    TOOLS_DIR.mkdir(parents=True, exist_ok=True)
    install_env = os.environ.copy()
    install_env.update(
        GOBIN=str(TOOLS_DIR), GOOS=goenv["GOHOSTOS"], GOARCH=goenv["GOHOSTARCH"],
        CGO_ENABLED="0", GOTOOLCHAIN=goenv["GOVERSION"],
    )
    print(f"Go {goenv['GOVERSION']}; scan target {target}/{goenv['GOHOSTARCH']} (CGO disabled)", flush=True)
    binaries = {}
    failed = False
    for name, spec in TOOLS.items():
        binary = TOOLS_DIR / (name + (".exe" if goenv["GOHOSTOS"] == "windows" else ""))
        if not installed_matches(go, binary, spec, goenv):
            log = reports / ("install-" + name + ".log")
            log.write_bytes(b"")
            print(f"Installing {name} {spec[2]}...", flush=True)
            code = run([go, "install", spec[0] + "@" + spec[2]], install_env, log)
            if code or not installed_matches(go, binary, spec, goenv):
                print(f"FAIL: {name} installation; see {log.relative_to(ROOT)}", flush=True)
                failed = True
                continue
        binaries[name] = str(binary)
        print(f"Ready: {name} {spec[2]}", flush=True)
    if args.install_only:
        return int(failed)

    scan_env = install_env.copy()
    scan_env["GOOS"] = target
    # Keep gosec's optional external AI integration disabled for local scans.
    for key in ("GOSEC_AI_PROVIDER", "GOSEC_AI_API_KEY", "GOSEC_AI_BASE_URL"):
        scan_env.pop(key, None)
    results = []

    def record(name, code, report, log):
        results.append({"scanner": name, "exit_code": code, "report": str(report.relative_to(ROOT)), "log": str(log.relative_to(ROOT))})
        status = "PASS" if code == 0 else "FAIL (findings or scan error)"
        print(f"{status}: {name}; {report.relative_to(ROOT)}; {log.relative_to(ROOT)}", flush=True)

    if "govulncheck" in binaries:
        report, log = reports / "govulncheck.json", reports / "govulncheck.log"
        log.write_bytes(b"")
        print("Scanning Go vulnerabilities...", flush=True)
        code = run([binaries["govulncheck"], "-json", "./..."], scan_env, log, output=report)
        if code == 0:
            # JSON mode exits zero even for vulnerabilities. Conversion restores
            # govulncheck's normal finding exit code without scanning twice.
            code = run([binaries["govulncheck"], "-mode=convert", "-format=text", "-show=verbose"], scan_env, log, source=report)
        record("govulncheck", code, report, log)

    if "gosec" in binaries:
        report, log = reports / "gosec.json", reports / "gosec.log"
        report.unlink(missing_ok=True)
        log.write_bytes(b"")
        print("Scanning Go source security...", flush=True)
        code = run([
            binaries["gosec"], "-fmt=json", "-out=" + str(report),
            "-stdout", "-verbose=text", "./...",
        ], scan_env, log)
        record("gosec", code, report, log)

    if "gitleaks" in binaries:
        for mode, name, extra in (("git", "gitleaks-history", ["--log-opts=--all"]), ("dir", "gitleaks-files", [])):
            report, log = reports / (name + ".json"), reports / (name + ".log")
            report.unlink(missing_ok=True)
            log.write_bytes(b"")
            print(f"Scanning secrets: {mode}...", flush=True)
            code = run([
                binaries["gitleaks"], mode, *extra, "--redact=100", "--no-banner",
                "--config=" + str(ROOT / ".gitleaks.toml"), "--report-format=json",
                "--report-path=" + str(report), ".",
            ], scan_env, log)
            record(name, code, report, log)

    summary = {
        "go_version": goenv["GOVERSION"], "goos": target, "goarch": goenv["GOHOSTARCH"],
        "installation_failed": failed, "results": results,
    }
    (reports / "summary.json").write_text(json.dumps(summary, indent=2) + "\n", encoding="utf-8")
    return int(failed or any(item["exit_code"] != 0 for item in results))


if __name__ == "__main__":
    try:
        sys.exit(main())
    except KeyboardInterrupt:
        print("Security check interrupted.", file=sys.stderr)
        sys.exit(130)
