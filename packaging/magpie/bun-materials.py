"""Prepare a versioned source release before pushing the Linux Bun image."""

import hashlib
import json
import os
from pathlib import Path
import runpy
import subprocess
import tempfile


HERE = Path(__file__).resolve().parent
INSTALLER = runpy.run_path(str(HERE / "install-bun.py"))
VERSION = INSTALLER["VERSION"]
COMMIT = INSTALLER["COMMIT"]
TAG = f"bun-materials-{VERSION}"
# GitHub limits each individual release asset to less than 2 GiB.
PART_BYTES = 1536 * 1024 * 1024


def sha256(data):
    return hashlib.sha256(data).hexdigest()


def gh(*args):
    return subprocess.check_output(["gh", *args])


def upstream(project, commit, path):
    return gh("api", "-H", "Accept: application/vnd.github.raw+json",
              f"repos/oven-sh/{project}/contents/{path}?ref={commit}")


def source_pins():
    package = json.loads(upstream("bun", COMMIT, "package.json"))
    if (package["version"] != VERSION or package["scripts"].get("build:release:local") !=
            "bun scripts/build.ts --profile=release-local --build-dir=build/release-local"):
        raise ValueError("Bun source does not match the installer or local build recipe")
    pins = {"bun": COMMIT}
    for name, key in (("WebKit", "WEBKIT_VERSION"), ("tinycc", "TINYCC_COMMIT")):
        script = upstream("bun", COMMIT, f"scripts/build/deps/{name.lower()}.ts").decode()
        prefix = f'const {key} = "'
        matches = [line.removeprefix("export ").removeprefix(prefix).removesuffix('";')
                   for line in script.splitlines() if line.removeprefix("export ").startswith(prefix)]
        if len(matches) != 1:
            raise ValueError(f"Review the new Bun source pin for {name}")
        commit = matches[0].removeprefix("autobuild-") if name == "WebKit" else matches[0]
        if len(commit) != 40 or commit.strip("0123456789abcdef"):
            raise ValueError(f"Invalid Bun source pin for {name}")
        pins[name] = commit
        if name == "tinycc":
            if 'repo: "oven-sh/tinycc"' not in script or script.count("patches:") != 1:
                raise ValueError("Review the new TinyCC source and patch set")
            patches, _ = json.JSONDecoder().raw_decode(script.split("patches:", 1)[1].lstrip())
            if not isinstance(patches, list) or not patches or any(
                    not p.startswith("patches/tinycc/") or not p.endswith(".patch") or
                    p != "patches/tinycc/" + Path(p).name or len(p.split()) != 1 for p in patches):
                raise ValueError("Review the new TinyCC patch set")
    return pins, patches


def patch_series(commit, patches):
    # Local dependency overrides skip Bun's fetch-and-patch stage. Check the actual
    # patches in recipe order against just their upstream inputs before publishing.
    lines = []
    with tempfile.TemporaryDirectory() as directory:
        for path in patches:
            data = upstream("bun", COMMIT, path)
            before = [line[4:] for line in data.decode().splitlines() if line.startswith("--- ")]
            after = [line[4:] for line in data.decode().splitlines() if line.startswith("+++ ")]
            strip = int(bool(before) and before[0].startswith("a/"))
            if not before or len(before) != len(after):
                raise ValueError(f"Missing patch targets in {path}")
            for old, new in zip(before, after):
                name = Path(old).name
                if (old != ("a/" if strip else "") + name or new != ("b/" if strip else "") + name
                        or not name.endswith((".h", ".c"))):
                    raise ValueError(f"Unexpected TinyCC patch target: {old}")
                target = Path(directory, name)
                if not target.exists():
                    target.write_bytes(upstream("tinycc", commit, name))
            subprocess.run(["patch", "-f", f"-p{strip}"], cwd=directory, input=data, check=True)
            lines.append(f"{strip} {path}\n")
    return "".join(lines).encode()


def notices(pins, url):
    license_md = upstream("bun", COMMIT, "LICENSE.md")
    if sha256(license_md) != INSTALLER["LICENSE_SHA256"]:
        raise ValueError("Bun notice digest mismatch")
    files = {
        "THIRD-PARTY-NOTICES.md": license_md,
        "JavaScriptCore-COPYING.LIB": upstream("WebKit", pins["WebKit"], "Source/JavaScriptCore/COPYING.LIB"),
        "WebCore-LICENSE-APPLE": upstream("WebKit", pins["WebKit"], "Source/WebCore/LICENSE-APPLE"),
        "LGPL-2.0.txt": upstream("WebKit", pins["WebKit"], "Source/WebCore/LICENSE-LGPL-2"),
        "LGPL-2.1.txt": upstream("WebKit", pins["WebKit"], "Source/WebCore/LICENSE-LGPL-2.1"),
        "TinyCC-COPYING": upstream("tinycc", pins["tinycc"], "COPYING"),
        "relink.sh": (HERE / "relink.sh").read_bytes(),
    }
    if (not all(files.values()) or b"Version 2, June 1991" not in files["LGPL-2.0.txt"] or
            b"Version 2, June 1991" not in files["JavaScriptCore-COPYING.LIB"] or
            b"Version 2.1, February 1999" not in files["LGPL-2.1.txt"] or
            b"Version 2.1, February 1999" not in files["TinyCC-COPYING"]):
        raise ValueError("Missing or unexpected upstream license text")
    sources = [f"{name} https://github.com/oven-sh/{name}/tree/{commit}" for name, commit in pins.items()]
    for arch in ("amd64", "arm64"):
        asset, digest = INSTALLER["ASSETS"][f"linux-{arch}"]
        sources.append(f"linux/{arch} {asset}.zip SHA-256 {digest}")
    files["REDISTRIBUTION.txt"] = (f"""Bun {VERSION} (MIT) includes statically linked JavaScriptCore/WebCore (LGPL 2)
and TinyCC (LGPL 2.1). See the accompanying license texts and upstream
THIRD-PARTY-NOTICES.md for attribution, additional components and terms.
Modification for your own use and reverse engineering for debugging such
modifications are permitted. This image uses the unmodified upstream Bun.

Corresponding sources, build scripts, patches and relinking instructions:
{url}

""" + "\n".join(sources) + "\n").encode()
    return files


def snapshot(project, commit, dest):
    """Archive the exact Git tree without checking out or running upstream code."""
    hashes = {}
    with tempfile.TemporaryDirectory() as repo:
        git = ["git", "-C", repo]
        subprocess.run([*git, "init", "--bare", "--quiet"], check=True)
        subprocess.run([*git, "fetch", "--quiet", "--no-tags", "--depth=1",
                        f"https://github.com/oven-sh/{project}.git", commit], check=True)
        if subprocess.check_output([*git, "rev-parse", "FETCH_HEAD^{commit}"]).decode().strip() != commit:
            raise ValueError(f"Unexpected {project} commit")
        with subprocess.Popen([*git, "archive", "--format=tar.gz", "-1", f"--prefix={project}/", commit],
                              stdout=subprocess.PIPE) as proc:
            while data := proc.stdout.read(min(PART_BYTES, 1024 * 1024)):
                name = f"{project}-{commit}.tar.gz.{len(hashes):03d}"
                digest = hashlib.sha256()
                with (dest / name).open("xb") as part:
                    while data:
                        digest.update(data)
                        part.write(data)
                        if part.tell() == PART_BYTES:
                            break
                        data = proc.stdout.read(min(PART_BYTES - part.tell(), 1024 * 1024))
                hashes[name] = digest.hexdigest()
            if proc.wait() or not hashes:
                raise ValueError(f"Could not archive {project}")
    return hashes


def checksums(hashes):
    return "".join(f"{digest}  {name}\n" for name, digest in sorted(hashes.items())).encode()


def notes(repo, checksum):
    return f"""Bun {VERSION} redistribution materials for Linux amd64 and arm64

Use the attached source parts, not GitHub's automatic repository archives.
`SHA256SUMS` SHA-256: `{checksum}`

In an empty directory on the target Linux architecture:

```sh
gh release download {TAG} --repo {repo}
sha256sum -c SHA256SUMS
bash relink.sh prepare
# Optionally edit the extracted WebKit or tinycc sources.
bash relink.sh build
```

See REDISTRIBUTION.txt for the upstream commits and Linux ZIP hashes. The
source form includes Bun's build system, its C++ bindings, the pinned WebKit
and TinyCC trees and Bun's ordered TinyCC patches. Follow bun/CONTRIBUTING.md to install
the build toolchain and bootstrap Bun. Other build dependencies need network
access. The result is a local rebuild, not a claim of byte-identical output."""


def verify(release, repo, pins, files, *, draft=False):
    if not release or release["tag_name"] != TAG or release["draft"] != draft or not release["prerelease"]:
        raise ValueError("Wrong Bun release tag or publication state")
    assets = {a["name"]: a for a in release["assets"]}
    expected = {name: sha256(data) for name, data in files.items()}
    for project, commit in pins.items():
        prefix = f"{project}-{commit}.tar.gz."
        count = sum(name.startswith(prefix) for name in assets)
        if not count:
            raise ValueError(f"Missing {project} sources")
        for i in range(count):
            name = f"{prefix}{i:03d}"
            part = assets.get(name)
            if not part or part["size"] > PART_BYTES or (i + 1 < count and part["size"] != PART_BYTES):
                raise ValueError(f"Incomplete source part: {name}")
            expected[name] = (part.get("digest") or "").removeprefix("sha256:")
    manifest = checksums(expected)
    expected["SHA256SUMS"] = sha256(manifest)
    if assets.keys() != expected.keys() or len(assets) != len(release["assets"]):
        raise ValueError("Unexpected or missing Bun release assets")
    for name, digest in expected.items():
        asset = assets[name]
        if (asset["state"] != "uploaded" or asset["size"] <= 0 or len(digest) != 64 or
                digest.strip("0123456789abcdef") or asset.get("digest") != "sha256:" + digest):
            raise ValueError(f"Unverified release asset: {name}")
    if release["body"].replace("\r\n", "\n").strip() != notes(repo, expected["SHA256SUMS"]):
        raise ValueError("Release notes do not bind the verified checksums")
    return manifest


def find_release(repo):
    result = subprocess.run(["gh", "release", "view", TAG, "--repo", repo, "--json", "databaseId"],
                            capture_output=True, text=True)
    if result.returncode and result.stderr.strip() == "release not found":
        return None
    result.check_returncode()
    release_id = json.loads(result.stdout)["databaseId"]
    return json.loads(gh("api", f"repos/{repo}/releases/{release_id}"))


def publish(repo, pins, files):
    release = find_release(repo)
    prepared = None
    if release is None:
        with tempfile.TemporaryDirectory() as directory:
            dest = Path(directory)
            hashes = {}
            for name, data in files.items():
                (dest / name).write_bytes(data)
                hashes[name] = sha256(data)
            for project, commit in pins.items():
                hashes.update(snapshot(project, commit, dest))
            prepared = checksums(hashes)
            (dest / "SHA256SUMS").write_bytes(prepared)
            gh("release", "create", TAG, "--repo", repo, "--draft", "--prerelease",
               "--target", os.environ["GITHUB_SHA"], "--title", f"Bun {VERSION} redistribution materials",
               "--notes", notes(repo, sha256(prepared)), *sorted(dest.iterdir()))
        release = find_release(repo)
    if release and release["draft"]:
        uploaded = verify(release, repo, pins, files, draft=True)
        if prepared is not None and uploaded != prepared:
            raise ValueError("GitHub did not receive the prepared source archives")
        gh("api", "--method", "PATCH", f"repos/{repo}/releases/{release['id']}",
           "-F", "draft=false", "-f", "make_latest=false")
        release = find_release(repo)
        if verify(release, repo, pins, files) != uploaded:
            raise ValueError("Published materials differ from verified draft")
        return uploaded
    if prepared is not None:
        raise ValueError("Could not identify the new materials draft")
    return verify(release, repo, pins, files)


def main():
    if os.environ["BUN_VERSION"] != VERSION:
        raise ValueError("Image version differs from the tested Bun lock")
    repo = os.environ["GITHUB_REPOSITORY"]
    if json.loads(gh("api", f"repos/{repo}"))["visibility"] != "public":
        raise ValueError("Public Bun images require a publicly accessible source release")
    url = f"https://github.com/{repo}/releases/tag/{TAG}"
    pins, patches = source_pins()
    files = notices(pins, url)
    files["TinyCC-patches.txt"] = patch_series(pins["tinycc"], patches)
    manifest = publish(repo, pins, files)
    # Never send the source archives or the GitHub credential to the image build.
    dest = Path("kit/redistribution")
    dest.mkdir()
    for name, data in files.items():
        (dest / name).write_bytes(data)
    (dest / "SHA256SUMS").write_bytes(manifest)
    print(f"Verified public Bun materials: {url}")


if __name__ == "__main__":
    main()
