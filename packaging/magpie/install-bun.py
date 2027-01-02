"""Install the upstream runtime in the current directory, without running it."""

import hashlib
import json
import os
from pathlib import Path
import platform
import shutil
import sys
import tempfile
from urllib.request import build_opener, HTTPRedirectHandler
from zipfile import ZipFile


# The kit and its lock are one checksummed unit. Never resolve latest at install time.
TARGETS = {f"{system}-{arch}": f"bun-{system}-{cpu}" for system in ("linux", "darwin", "windows")
           for arch, cpu in (("amd64", "x64-baseline"), ("arm64", "aarch64"))}


def supported(version):
    parts = version.split(".")
    return (len(parts) == 3 and parts[0] == "1" and
            all(p.isascii() and p.isdecimal() and str(int(p)) == p and int(p) < 2**32 for p in parts[1:])
            and int(parts[1]) >= 4)


def validate(lock):
    if (lock.keys() != {"version", "commit", "license_sha256", "sha256"} or
            not supported(lock["version"]) or lock["sha256"].keys() != TARGETS.keys()):
        raise ValueError("Invalid Bun version or platform set")
    if len(lock["commit"]) != 40 or lock["commit"].strip("0123456789abcdef"):
        raise ValueError("Invalid Bun source commit")
    for digest in (lock["license_sha256"], *lock["sha256"].values()):
        if len(digest) != 64 or digest.strip("0123456789abcdef"):
            raise ValueError("Invalid Bun SHA-256")
    return lock


LOCK = validate(json.loads(Path(__file__).with_name("bun-lock.json").read_bytes()))
VERSION = LOCK["version"]
COMMIT = LOCK["commit"]
LICENSE_SHA256 = LOCK["license_sha256"]
ASSETS = {target: (name, LOCK["sha256"][target]) for target, name in TARGETS.items()}


class HTTPSRedirects(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not newurl.lower().startswith("https://"):
            raise SystemExit("Refusing non-HTTPS redirect")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def fetch(url, dest, expected):
    digest = hashlib.sha256()
    with build_opener(HTTPSRedirects).open(url) as response, dest.open("xb") as output:
        while chunk := response.read(1024 * 1024):
            digest.update(chunk)
            output.write(chunk)
    if digest.hexdigest() != expected:
        raise SystemExit(f"SHA-256 mismatch for {url}; nothing installed")


def main():
    machine = platform.machine().lower()
    arch = {"x86_64": "amd64", "aarch64": "arm64"}.get(machine, machine)
    target = f"{platform.system().lower()}-{arch}"
    if target not in ASSETS:
        raise SystemExit(f"No Magpie runtime for {target}")
    kit = Path("magpie-target.txt")
    if kit.exists() and kit.read_text().strip() != target:
        raise SystemExit(f"Use the {target} kit and native Python for this machine")
    if sys.platform == "linux" and platform.libc_ver()[0] != "glibc":
        raise SystemExit("The Linux Magpie kit requires glibc")

    name, sha256 = ASSETS[target]
    binary = "bun.exe" if sys.platform == "win32" else "bun"
    notice = "BUN-LICENSE.txt"
    if os.path.lexists(binary):
        raise SystemExit(f"Refusing to overwrite {binary}; use a fresh directory")
    with tempfile.TemporaryDirectory(dir=".") as tmp:
        stage = Path(tmp)
        fetch(f"https://raw.githubusercontent.com/oven-sh/bun/{COMMIT}/LICENSE.md",
              stage / notice, LICENSE_SHA256)
        fetch(f"https://github.com/oven-sh/bun/releases/download/bun-v{VERSION}/{name}.zip",
              stage / "bun.zip", sha256)
        with ZipFile(stage / "bun.zip") as archive:
            # Write only the executable, never any archive-supplied paths.
            members = [m for m in archive.infolist() if Path(m.filename).name == binary]
            if len(members) != 1:
                raise SystemExit(f"Expected exactly one {binary} in {name}.zip")
            with archive.open(members[0]) as src, (stage / binary).open("xb") as dest:
                shutil.copyfileobj(src, dest)
        (stage / binary).chmod(0o755)
        (stage / notice).replace(notice)
        (stage / binary).replace(binary)
    print(f"Installed Bun {VERSION} for {target}. No services started or modes changed.")


if __name__ == "__main__":
    main()
