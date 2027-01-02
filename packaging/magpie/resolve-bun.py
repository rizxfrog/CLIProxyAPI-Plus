"""Resolve Bun once for a release and retain the tested lock for future runs."""

import hashlib
import json
import os
from pathlib import Path
import runpy
import subprocess
import sys
from urllib.parse import quote


HERE = Path(__file__).resolve().parent
INSTALLER = runpy.run_path(str(HERE / "install-bun.py"))
LOCK_NAME = "bun-lock.json"
UPSTREAM = "repos/oven-sh/bun"


def api(path, accept="application/vnd.github+json"):
    return subprocess.check_output(["gh", "api", "-H", f"Accept: {accept}", path])


def releases(repo):
    page = 1
    while True:
        batch = json.loads(api(f"{repo}/releases?per_page=20&page={page}"))
        yield batch
        if len(batch) < 20:
            break
        page += 1


def version_of(release):
    tag = release["tag_name"]
    if not release["prerelease"] and not release["draft"] and tag.startswith("bun-v"):
        version = tag[5:]
        if INSTALLER["supported"](version):
            return version
    return None


def semver(version):
    return tuple(map(int, version.split(".")))


def latest():
    # GitHub's latest may eventually be a different major. Stay on supported 1.x.
    release = json.loads(api(f"{UPSTREAM}/releases/latest"))
    if version_of(release):
        return release
    for batch in releases(UPSTREAM):
        eligible = [r for r in batch if version_of(r)]
        if eligible:
            return max(eligible, key=lambda r: semver(version_of(r)))
    raise ValueError("No compatible stable Bun release")


def resolve(release):
    version = version_of(release)
    if not version:
        raise ValueError("Not a supported stable Bun release")
    ref = json.loads(api(f"{UPSTREAM}/git/ref/tags/bun-v{version}"))["object"]
    commit = ref["sha"]
    if ref["type"] != "commit" or release["target_commitish"] != commit:
        raise ValueError("Bun release and tag disagree about the source commit")
    digests = {}
    for target, name in INSTALLER["TARGETS"].items():
        matches = [a for a in release["assets"] if a["name"] == name + ".zip"]
        if (len(matches) != 1 or matches[0]["state"] != "uploaded" or matches[0]["size"] <= 0 or
                not (matches[0].get("digest") or "").startswith("sha256:")):
            raise ValueError(f"Missing or unverified Bun archive: {name}")
        digests[target] = matches[0]["digest"][7:]
    notice = api(f"{UPSTREAM}/contents/LICENSE.md?ref={commit}", "application/vnd.github.raw+json")
    if not notice:
        raise ValueError("Missing Bun license")
    return INSTALLER["validate"]({"version": version, "commit": commit, "sha256": digests,
                                  "license_sha256": hashlib.sha256(notice).hexdigest()})


def recorded(repo, release):
    assets = [a for a in release["assets"] if a["name"] == LOCK_NAME]
    if not assets:
        return None
    asset, = assets
    data = api(f"{repo}/releases/assets/{asset['id']}", "application/octet-stream")
    if asset["state"] != "uploaded" or asset.get("digest") != "sha256:" + hashlib.sha256(data).hexdigest():
        raise ValueError("Published Bun lock digest mismatch")
    return INSTALLER["validate"](json.loads(data))


def previous(repo, rejected):
    # Never guess by decrementing a patch version: only use locks from tested kits.
    for batch in releases(repo):
        for release in batch:
            if release["draft"] or release["tag_name"].startswith("bun-materials-"):
                continue
            lock = recorded(repo, release)
            if lock and semver(lock["version"]) < semver(rejected):
                return lock
    baseline = INSTALLER["LOCK"]
    if semver(baseline["version"]) < semver(rejected):
        return baseline
    raise ValueError("No earlier verified Bun lock available")


def plan(repo, release, rejected):
    lock = recorded(repo, release) if release else None
    if rejected:
        if lock:
            raise ValueError("Cannot change the Bun version of an existing release")
        lock = previous(repo, rejected)
    if lock:
        upstream = json.loads(api(f"{UPSTREAM}/releases/tags/bun-v{lock['version']}"))
        if resolve(upstream) != lock:
            raise ValueError("Official Bun metadata differs from the verified lock")
        return lock, False
    return resolve(latest()), release is not None


def main():
    repo = "repos/" + os.environ["GITHUB_REPOSITORY"]
    tag = os.environ["GITHUB_REF_NAME"]
    release = None
    if os.environ["GITHUB_EVENT_NAME"] == "push":
        release = json.loads(api(f"{repo}/releases/tags/{quote(tag, safe='')}"))
    if sys.argv[1:] == ["record"]:
        existing = recorded(repo, release)
        if existing is None:
            subprocess.run(["gh", "release", "upload", tag, HERE / LOCK_NAME], check=True)
            existing = recorded(repo, json.loads(api(f"{repo}/releases/{release['id']}")))
        if existing != INSTALLER["LOCK"]:
            raise ValueError("Cannot replace the Bun lock of an existing release")
        return
    lock, retryable = plan(repo, release, os.environ.get("REJECTED_VERSION"))
    print(f"Testing Bun {lock['version']} at {lock['commit']}")
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        print("lock=" + json.dumps(lock, separators=(",", ":")), file=output)
        print(f"retryable={str(retryable).lower()}", file=output)


if __name__ == "__main__":
    main()
