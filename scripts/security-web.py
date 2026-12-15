#!/usr/bin/env python3
"""Install portable ZAP and run a bounded, unauthenticated passive website audit.

Python standard library only. Tools stay in .tools/security-web; each run writes
its plan, logs, and HTML/JSON reports to security-reports/zap. No active scanner,
browser automation, form submission, login, or system-wide installation is used.
"""

from __future__ import annotations

import argparse
from collections import Counter
from datetime import datetime, timezone
import hashlib
import json
import os
from pathlib import Path, PurePosixPath
import platform
import re
import shutil
import socket
import stat
import subprocess
import sys
import tempfile
import time
from urllib.parse import urlsplit, urlunsplit
from urllib.request import Request, urlopen
import zipfile


ROOT = Path(__file__).resolve().parents[1]
TOOLS = ROOT / ".tools" / "security-web"
REPORTS = ROOT / "security-reports" / "zap"

# Official release assets and SHA-256 values verified on 2026-11-30.
# https://api.github.com/repos/zaproxy/zaproxy/releases/tags/v2.17.1
ZAP_VERSION = "2.17.1"
ZAP_ARCHIVE = "ZAP_2.17.1_Crossplatform.zip"
ZAP_URL = (
    "https://github.com/zaproxy/zaproxy/releases/download/v2.17.1/" + ZAP_ARCHIVE
)
ZAP_SHA256 = "128968bed4afebc7bc4d6170d34d31927f69e2b52913b164450c8567eef7100e"

# https://api.adoptium.net/v3/assets/latest/21/hotspot?architecture=x64&image_type=jre&os=windows&vendor=eclipse
JAVA_ARCHIVE = "OpenJDK21U-jre_x64_windows_hotspot_21.0.13.1_2.zip"
JAVA_URL = (
    "https://github.com/adoptium/temurin21-binaries/releases/download/"
    "jdk-21.0.13.1%2B2/" + JAVA_ARCHIVE
)
JAVA_SHA256 = "e15ee1e54a5a3b38027a09cedfa87bc3348d7dd3ce50866dd3d9671d7fffc6c1"
NO_WINDOW = subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0


def file_sha256(path: Path) -> str:
    digest = hashlib.sha256()
    with path.open("rb") as source:
        for chunk in iter(lambda: source.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def download(url: str, name: str, checksum: str) -> Path:
    cache = TOOLS / "downloads"
    cache.mkdir(parents=True, exist_ok=True)
    target = cache / name
    if target.is_file():
        if file_sha256(target) != checksum:
            raise RuntimeError(f"Checksum mismatch for cached {target}; remove this archive and retry.")
        return target
    print(f"Downloading {name} ...", flush=True)
    # An incomplete download never becomes an installable cache entry.
    temporary = target.with_suffix(target.suffix + ".part")
    request = Request(url, headers={"User-Agent": "nyande-security-web/1.0"})
    try:
        with urlopen(request, timeout=60) as response, temporary.open("wb") as output:
            shutil.copyfileobj(response, output, 1024 * 1024)
        if file_sha256(temporary) != checksum:
            raise RuntimeError(f"SHA-256 verification failed for {name}; refusing to install.")
        temporary.replace(target)
    finally:
        temporary.unlink(missing_ok=True)
    return target


def extract_verified(archive: Path, destination: Path, checksum: str) -> None:
    """Verify again before extraction; reject links, absolute paths, and traversal."""
    if file_sha256(archive) != checksum:
        raise RuntimeError(f"SHA-256 verification failed for {archive.name}.")
    if destination.exists():
        raise RuntimeError(f"Incomplete or conflicting installation at {destination}; inspect it before retrying.")
    TOOLS.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="unpack-", dir=TOOLS) as temporary:
        staging = Path(temporary) / "content"
        staging.mkdir()
        with zipfile.ZipFile(archive) as bundle:
            for member in bundle.infolist():
                # ZIP names use '/', but Windows also interprets '\\' and drive prefixes.
                member_path = PurePosixPath(member.filename.replace("\\", "/"))
                mode = member.external_attr >> 16
                if (
                    member_path.is_absolute()
                    or ".." in member_path.parts
                    or any(":" in part for part in member_path.parts)
                    or stat.S_ISLNK(mode)
                ):
                    raise RuntimeError(f"Unsafe archive entry: {member.filename!r}")
                output = (staging / Path(*member_path.parts)).resolve()
                if not output.is_relative_to(staging.resolve()):
                    raise RuntimeError(f"Archive entry escapes installation directory: {member.filename!r}")
            bundle.extractall(staging)
        (staging / ".verified-sha256").write_text(checksum, encoding="ascii")
        staging.rename(destination)


def installed_file(folder: Path, checksum: str, filename: str) -> Path | None:
    marker = folder / ".verified-sha256"
    if marker.is_file() and marker.read_text(encoding="ascii").strip() == checksum:
        matches = list(folder.rglob(filename))
        if len(matches) == 1:
            return matches[0]
    return None


def check_java(java: str | Path) -> bool:
    try:
        result = subprocess.run(
            [str(java), "-version"], capture_output=True, text=True,
            timeout=15, creationflags=NO_WINDOW,
        )
    except (OSError, subprocess.TimeoutExpired):
        return False
    match = re.search(r'version\s+"(\d+)', result.stderr + result.stdout)
    return result.returncode == 0 and match is not None and int(match.group(1)) >= 17


def install_tools() -> tuple[Path, Path]:
    java: Path | None = None
    portable_java = TOOLS / "temurin-21.0.13.1_2"
    java = installed_file(portable_java, JAVA_SHA256, "java.exe")
    if java is None:
        candidates = []
        if os.environ.get("JAVA_HOME"):
            candidates.append(Path(os.environ["JAVA_HOME"]) / "bin" / ("java.exe" if os.name == "nt" else "java"))
        if shutil.which("java"):
            candidates.append(Path(shutil.which("java")))
        java = next((candidate for candidate in candidates if check_java(candidate)), None)
    if java is None:
        if os.name != "nt" or platform.machine().lower() not in {"amd64", "x86_64"}:
            raise RuntimeError("Install Java 17 or newer and make java available on PATH (or set JAVA_HOME), then retry.")
        archive = download(JAVA_URL, JAVA_ARCHIVE, JAVA_SHA256)
        extract_verified(archive, portable_java, JAVA_SHA256)
        java = installed_file(portable_java, JAVA_SHA256, "java.exe")
    if java is None or not check_java(java):
        raise RuntimeError("Java 17+ could not be started. Inspect .tools/security-web or set JAVA_HOME.")

    zap_folder = TOOLS / f"zap-{ZAP_VERSION}"
    zap = installed_file(zap_folder, ZAP_SHA256, f"zap-{ZAP_VERSION}.jar")
    if zap is None:
        archive = download(ZAP_URL, ZAP_ARCHIVE, ZAP_SHA256)
        extract_verified(archive, zap_folder, ZAP_SHA256)
        zap = installed_file(zap_folder, ZAP_SHA256, f"zap-{ZAP_VERSION}.jar")
    if zap is None:
        raise RuntimeError("ZAP JAR missing after extraction.")
    return java, zap


def normalize_url(value: str) -> tuple[str, str]:
    if any(ord(char) < 33 or ord(char) == 127 for char in value) or "\\" in value:
        raise ValueError("URL must not contain whitespace, control characters, or backslashes.")
    if "${" in value:
        raise ValueError("Percent-encode braces in URLs; ZAP variable expressions are not allowed.")
    parsed = urlsplit(value)
    if parsed.scheme.lower() not in {"http", "https"} or not parsed.hostname:
        raise ValueError("Provide a full http:// or https:// URL.")
    if parsed.username is not None or parsed.password is not None:
        raise ValueError("Credentials in URLs are not supported.")
    scheme = parsed.scheme.lower()
    hostname = parsed.hostname.encode("idna").decode("ascii").lower()
    if ":" in hostname:
        hostname = f"[{hostname}]"
    port = parsed.port  # Also validates malformed port values.
    authority = hostname
    if port is not None and port != (443 if scheme == "https" else 80):
        authority += f":{port}"
    origin = f"{scheme}://{authority}"
    return urlunsplit((scheme, authority, parsed.path or "/", parsed.query, "")), origin


def make_plan(url: str, origin: str, report_dir: Path) -> dict:
    # Java regex quoting prevents URL punctuation from widening the crawl scope.
    origin_pattern = r"\Q" + origin.replace(r"\E", r"\E\\E\Q") + r"\E"
    return {
        "env": {
            "contexts": [{
                "name": "website", "urls": [origin + "/"],
                "includePaths": ["^" + origin_pattern + r"(?:/.*)?$"],
                "excludePaths": [
                    r"(?i)^" + origin_pattern + r"/.*(?:logout|logoff|signout|unsubscribe)(?:[/?].*)?$",
                ],
            }],
            "parameters": {
                "failOnError": True, "failOnWarning": False,
                "continueOnFailure": False, "progressToStdout": True,
                "maxDuration": 300,
            },
        },
        "jobs": [
            {"type": "passiveScan-config", "parameters": {"scanOnlyInScope": True}},
            {
                "type": "spider",
                "parameters": {
                    "context": "website", "url": url, "maxDuration": 1,
                    "maxDepth": 2, "maxChildren": 20, "threadCount": 2,
                    "acceptCookies": True, "handleParameters": "ignore_value",
                    "logoutAvoidance": True, "postForm": False, "processForm": False,
                    "parseComments": False, "parseGit": False, "parseDsStore": False,
                    "parseSVNEntries": False, "parseRobotsTxt": False,
                    "parseSitemapXml": False,
                },
                "tests": [
                    {
                        "name": "At least one URL was discovered", "type": "stats",
                        "statistic": "automation.spider.urls.added", "operator": ">=",
                        "value": 1, "onFail": "error",
                    },
                    {
                        "name": "Target returned a successful response or redirect",
                        "type": "url", "url": url, "operator": "or",
                        "responseHeaderRegex": r"^HTTP/\S+\s+[23]\d\d(?:\s|$)",
                        "onFail": "error",
                    },
                ],
            },
            {"type": "passiveScan-wait", "parameters": {"maxDuration": 2}},
            *[{
                "type": "report", "alwaysRun": True,
                "parameters": {
                    "template": template, "reportDir": str(report_dir),
                    "reportFile": name, "reportTitle": "Website passive security audit",
                    "reportDescription": "Unauthenticated same-origin crawl; passive rules only.",
                    "displayReport": False,
                },
            } for template, name in [("traditional-html", "report.html"), ("traditional-json", "report.json")]],
            {
                "type": "exitStatus", "alwaysRun": True,
                "parameters": {"errorLevel": "Medium", "warnLevel": "Low"},
            },
        ],
    }


def run_scan(java: Path, zap: Path, url: str, origin: str) -> int:
    run_name = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%S.%fZ")
    report_dir = REPORTS / run_name
    report_dir.mkdir(parents=True)
    plan_path = report_dir / "plan.yaml"
    plan_path.write_text(json.dumps(make_plan(url, origin, report_dir), indent=2), encoding="utf-8")
    log_path = report_dir / "zap.log"
    with socket.socket() as listener:
        listener.bind(("127.0.0.1", 0))
        port = listener.getsockname()[1]
    # Global exclusions add a second boundary beyond the context. ZAP's traditional
    # spider handles redirects itself, checking discovered URLs against scope.
    escaped_origin = r"\Q" + origin + r"\E"
    exclude_outside = "^(?!" + escaped_origin + r"(?:/|$)).*"
    command = [
        str(java), "-Xmx1024m", "-Djava.awt.headless=true", "-jar", str(zap),
        "-cmd", "-silent", "-host", "127.0.0.1", "-port", str(port),
        "-dir", str(report_dir / "zap-home"),
        "-config", "api.enabled=false",
        "-config", "network.connection.timeoutInSecs=15",
        "-config", "network.globalExclusions.exclusions.exclusion(0).name=Outside requested origin",
        "-config", "network.globalExclusions.exclusions.exclusion(0).value=" + exclude_outside,
        "-config", "network.globalExclusions.exclusions.exclusion(0).enabled=true",
        "-autorun", str(plan_path),
    ]
    print(f"ZAP {ZAP_VERSION}: passive crawl of {url}", flush=True)
    print("Limits: same origin, 1 minute, depth 2, 2 crawler threads; forms disabled.", flush=True)
    print(f"Log: {log_path}", flush=True)
    with log_path.open("w", encoding="utf-8") as log:
        process = subprocess.Popen(command, cwd=zap.parent, stdout=log, stderr=subprocess.STDOUT, creationflags=NO_WINDOW)
        started = time.monotonic()
        next_progress = started + 30
        try:
            while process.poll() is None:
                if time.monotonic() - started > 420:
                    raise TimeoutError("ZAP exceeded its 7 minute process limit; inspect the log.")
                if time.monotonic() >= next_progress:
                    print("ZAP is running; output is being saved to the log.", flush=True)
                    next_progress += 30
                time.sleep(1)
        except BaseException:
            process.terminate()
            try:
                process.wait(timeout=10)
            except subprocess.TimeoutExpired:
                process.kill()
                process.wait()
            raise

    json_report = report_dir / "report.json"
    html_report = report_dir / "report.html"
    print(f"HTML report: {html_report}")
    print(f"JSON report: {json_report}")
    if not json_report.is_file() or not html_report.is_file():
        raise RuntimeError(f"ZAP did not produce both reports. Inspect {log_path}")
    data = json.loads(json_report.read_text(encoding="utf-8-sig"))
    alerts = [alert for site in data.get("site", []) for alert in site.get("alerts", [])]
    counts = Counter(str(alert.get("riskcode", "unknown")) for alert in alerts)
    print("Alert types: " + ", ".join(f"{name}={counts[code]}" for code, name in [("3", "high"), ("2", "medium"), ("1", "low"), ("0", "informational")]))
    result = process.returncode
    print(f"ZAP exit code: {result} (0=clean, 1=medium/high findings or errors, 2=low findings/warnings).")
    return result if result in (0, 1, 2) else 1


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("url", nargs="?", help="Website URL; only its exact origin is crawled.")
    parser.add_argument("--install-only", action="store_true", help="Download and verify portable tools without contacting a website.")
    args = parser.parse_args()
    if not args.install_only and not args.url:
        parser.error("a website URL is required unless --install-only is used")
    try:
        target = normalize_url(args.url) if args.url else None
        java, zap = install_tools()
        if args.install_only:
            print(f"Ready: ZAP {ZAP_VERSION}\nJava: {java}\nZAP: {zap}")
            return 0
        return run_scan(java, zap, *target)
    except (OSError, ValueError, RuntimeError, zipfile.BadZipFile, TimeoutError) as error:
        print(f"Security check failed: {error}", file=sys.stderr)
        return 1
    except KeyboardInterrupt:
        print("Security check interrupted.", file=sys.stderr)
        return 130


if __name__ == "__main__":
    raise SystemExit(main())
