"""Offline release tests: local Git trees plus GitHub-shaped asset metadata."""

from copy import deepcopy
import hashlib
import importlib.util
import json
import os
from pathlib import Path
import subprocess
import tempfile
import unittest
from unittest.mock import patch


spec = importlib.util.spec_from_file_location("materials", Path(__file__).with_name("bun-materials.py"))
materials = importlib.util.module_from_spec(spec)
spec.loader.exec_module(materials)
spec = importlib.util.spec_from_file_location("resolver", Path(__file__).with_name("resolve-bun.py"))
resolver = importlib.util.module_from_spec(spec)
spec.loader.exec_module(resolver)
REPO = "example/server"


def git_tree(root, name, path, data):
    repo = root / (name + ".git")
    subprocess.run(["git", "init", "-q", "--bare", repo], check=True)
    stream = ("commit refs/heads/main\ncommitter Test <test@example.org> 1000000000 +0000\n"
              f"data 4\ntest\nM 100644 inline {path}\ndata {len(data)}\n{data}\n\n")
    subprocess.run(["git", "-C", repo, "fast-import", "--quiet"], input=stream, check=True, text=True)
    return subprocess.check_output(["git", "-C", repo, "rev-parse", "refs/heads/main"], text=True).strip()


class MaterialsTest(unittest.TestCase):
    def setUp(self):
        directory = tempfile.TemporaryDirectory()
        self.addCleanup(directory.cleanup)
        self.root = Path(directory.name)
        env = patch.dict(os.environ, {
            "GIT_CONFIG_COUNT": "1", "GIT_CONFIG_KEY_0": f"url.{self.root.as_uri()}/.insteadOf",
            "GIT_CONFIG_VALUE_0": "https://github.com/oven-sh/", "GIT_ALLOW_PROTOCOL": "file",
            "GITHUB_SHA": "f" * 40, "GITHUB_REPOSITORY": REPO,
        })
        env.start()
        self.addCleanup(env.stop)

    def test_source_parts_prepare_and_reuse(self):
        pins = {
            "bun": git_tree(self.root, "bun", "patches/tinycc/tcc.h.patch",
                            "--- tcc.h\n+++ tcc.h\n@@ -1 +1 @@\n-old\n+patched\n"),
            "WebKit": git_tree(self.root, "WebKit", "Source/a.cpp", "source\n"),
            "tinycc": git_tree(self.root, "tinycc", "tcc.h", "old\n"),
        }
        files = {"relink.sh": (materials.HERE / "relink.sh").read_bytes(), "LGPL-2.0.txt": b"notice",
                 "TinyCC-patches.txt": b"0 patches/tinycc/tcc.h.patch\n"}
        downloaded = self.root / "assets"
        downloaded.mkdir()
        release = {"tag_name": materials.TAG, "prerelease": True, "draft": True, "id": 42, "assets": []}

        def receive(*args):
            if args[:2] == ("release", "create"):
                release["body"] = args[args.index("--notes") + 1]
                for path in args:
                    if isinstance(path, Path):
                        data = path.read_bytes()
                        (downloaded / path.name).write_bytes(data)
                        release["assets"].append({"name": path.name, "state": "uploaded", "size": len(data),
                                                  "digest": "sha256:" + hashlib.sha256(data).hexdigest()})
            elif args[:3] == ("api", "--method", "PATCH"):
                release["draft"] = False
            else:
                self.fail(args)

        with (patch.object(materials, "PART_BYTES", 100),
              patch.object(materials, "find_release", side_effect=[None, release, release]),
              patch.object(materials, "gh", side_effect=receive)):
            manifest = materials.publish(REPO, pins, files)
            self.assertEqual(manifest, (downloaded / "SHA256SUMS").read_bytes())
            self.assertFalse(release["draft"])
            self.assertGreater(len(list(downloaded.glob("WebKit-*.tar.gz.*"))), 1)
            with patch.object(materials, "find_release", return_value=release):
                self.assertEqual(materials.publish(REPO, pins, files), manifest)
            for field, value in (("name", "foreign"), ("size", 0), ("digest", None),
                                 ("digest", "sha256:" + "3" * 64), ("state", "open")):
                broken = deepcopy(release)
                next(a for a in broken["assets"] if a["name"].startswith("WebKit-"))[field] = value
                with self.subTest(field=field), self.assertRaises(ValueError):
                    materials.verify(broken, REPO, pins, files)
            for key, value in (("draft", True), ("tag_name", "bun-materials-0.0.1"), ("body", "unrelated"),
                               ("assets", [a for a in release["assets"] if a["name"] != "LGPL-2.0.txt"])):
                with self.subTest(key=key), self.assertRaises(ValueError):
                    materials.verify({**release, key: value}, REPO, pins, files)

        result = subprocess.run(["bash", "relink.sh", "prepare"], cwd=downloaded, capture_output=True, text=True)
        self.assertEqual(result.returncode, 0, result.stderr)
        self.assertEqual((downloaded / "WebKit/Source/a.cpp").read_text(), "source\n")
        self.assertEqual((downloaded / "tinycc/tcc.h").read_text(), "patched\n")

    def test_invalid_draft_is_never_published(self):
        partial = {"draft": True, "tag_name": materials.TAG, "prerelease": True, "assets": []}
        with (patch.object(materials, "find_release", return_value=partial),
              patch.object(materials, "gh", side_effect=AssertionError("published incomplete draft")),
              self.assertRaisesRegex(ValueError, "Missing WebKit sources")):
            materials.publish(REPO, {"WebKit": "f" * 40}, {})

    def test_image_must_match_tested_lock_and_use_public_materials(self):
        with patch.dict(os.environ, BUN_VERSION="wrong"), self.assertRaisesRegex(ValueError, "tested Bun lock"):
            materials.main()
        with (patch.dict(os.environ, BUN_VERSION=materials.VERSION),
              patch.object(materials, "gh", return_value=b'{"visibility":"private"}'),
              self.assertRaisesRegex(ValueError, "publicly accessible")):
            materials.main()

    def test_dependency_change_and_wrong_license_stop_packaging(self):
        package = json.dumps({"version": materials.VERSION, "scripts": {
            "build:release:local": "bun scripts/build.ts --profile=release-local --build-dir=build/release-local"
        }}).encode()
        webkit = ('export const WEBKIT_VERSION = "' + 'a' * 40 + '";').encode()
        tinycc = ('const TINYCC_COMMIT = "' + 'b' * 40 + '";\nrepo: "oven-sh/tinycc",\n'
                  'patches: ["new.patch"]').encode()
        with (patch.object(materials, "upstream", side_effect=[package, webkit, tinycc]),
              self.assertRaisesRegex(ValueError, "TinyCC")):
            materials.source_pins()
        with (patch.object(materials, "upstream", return_value=b"modified"),
              self.assertRaisesRegex(ValueError, "digest mismatch")):
            materials.notices({}, "https://example.org")


class ResolutionTest(unittest.TestCase):
    def setUp(self):
        self.release = {"tag_name": "bun-v1.10.0", "draft": False, "prerelease": False,
                        "target_commitish": "c" * 40, "assets": [
                            {"name": name + ".zip", "size": 8, "state": "uploaded",
                             "digest": "sha256:" + hashlib.sha256(name.encode()).hexdigest()}
                            for name in resolver.INSTALLER["TARGETS"].values()]}
        self.api = {
            resolver.UPSTREAM + "/releases/latest": self.release,
            resolver.UPSTREAM + "/git/ref/tags/bun-v1.10.0": {"object": {"type": "commit", "sha": "c" * 40}},
            resolver.UPSTREAM + "/contents/LICENSE.md?ref=" + "c" * 40: b"license",
        }

        def serve(path, accept=None):
            value = self.api[path]
            return value if isinstance(value, bytes) else json.dumps(value).encode()

        api = patch.object(resolver, "api", side_effect=serve)
        api.start()
        self.addCleanup(api.stop)

    def test_latest_stable_range_and_all_platform_hashes(self):
        for version in ("1.3.99", "1.4.0-rc.1", "1.5.0-beta", "canary", "1.4.5+canary", "2.0.0", "1.4"):
            self.assertIsNone(resolver.version_of(dict(self.release, tag_name="bun-v" + version)))
        self.assertEqual(resolver.version_of(dict(self.release, tag_name="bun-v1.4.0")), "1.4.0")
        self.api[resolver.UPSTREAM + "/releases/latest"] = dict(self.release, tag_name="bun-v2.0.0")
        self.api[resolver.UPSTREAM + "/releases?per_page=20&page=1"] = [
            dict(self.release, tag_name="bun-v1.11.0", draft=True),
            dict(self.release, tag_name="bun-v1.12.0", prerelease=True),
            dict(self.release, tag_name="bun-v1.9.9"), self.release]
        lock, retryable = resolver.plan(REPO, {"assets": []}, None)
        self.assertTrue(retryable)
        self.assertEqual(lock["version"], "1.10.0")
        self.assertEqual(lock["license_sha256"], hashlib.sha256(b"license").hexdigest())
        for system in ("linux", "windows", "darwin"):
            for arch, cpu in (("amd64", "x64-baseline"), ("arm64", "aarch64")):
                self.assertEqual(lock["sha256"][f"{system}-{arch}"],
                                 hashlib.sha256(f"bun-{system}-{cpu}".encode()).hexdigest())

    def test_bad_archive_or_source_metadata_is_not_a_compatibility_failure(self):
        for field, value in (("digest", None), ("digest", "sha256:" + "z" * 64),
                             ("name", "wrong.zip"), ("state", "open"), ("size", 0)):
            release = deepcopy(self.release)
            release["assets"][-1][field] = value
            with self.subTest(field=field), self.assertRaises(ValueError):
                resolver.resolve(release)
        with self.assertRaisesRegex(ValueError, "disagree"):
            resolver.resolve(dict(self.release, target_commitish="e" * 40))

    def test_fallback_uses_verified_history_and_same_tag_never_floats(self):
        lock = resolver.resolve(self.release)
        data = json.dumps(lock).encode()
        product = {"tag_name": "v1", "draft": False, "assets": [{"id": 33, "name": "bun-lock.json",
                   "state": "uploaded", "digest": "sha256:" + hashlib.sha256(data).hexdigest()}]}
        self.api[REPO + "/releases/assets/33"] = data
        self.api[REPO + "/releases?per_page=20&page=1"] = [dict(product, draft=True), product]
        self.api[resolver.UPSTREAM + "/releases/tags/bun-v1.10.0"] = self.release
        del self.api[resolver.UPSTREAM + "/releases/latest"]
        self.assertEqual(resolver.plan(REPO, {"assets": []}, "1.11.0"), (lock, False))
        self.assertEqual(resolver.plan(REPO, product, None), (lock, False))
        with self.assertRaisesRegex(ValueError, "existing release"):
            resolver.plan(REPO, product, "1.11.0")
        self.release["assets"][1]["digest"] = "sha256:" + "a" * 64
        with self.assertRaisesRegex(ValueError, "metadata differs"):
            resolver.plan(REPO, product, None)
        self.api[REPO + "/releases/assets/33"] = data + b" "
        with self.assertRaisesRegex(ValueError, "digest mismatch"):
            resolver.plan(REPO, product, None)

    def test_first_release_fallback_and_exhaustion(self):
        self.api[REPO + "/releases?per_page=20&page=1"] = []
        baseline = resolver.INSTALLER["LOCK"]
        self.assertEqual(resolver.previous(REPO, "1.99.0"), baseline)
        with self.assertRaisesRegex(ValueError, "No earlier verified"):
            resolver.previous(REPO, baseline["version"])

    def test_autobuild_pin_and_ordered_mixed_strip_patches(self):
        package = json.dumps({"version": materials.VERSION, "scripts": {
            "build:release:local": "bun scripts/build.ts --profile=release-local --build-dir=build/release-local"
        }}).encode()
        webkit = ('export const WEBKIT_VERSION = "autobuild-' + 'a' * 40 + '";').encode()
        tinycc = ('const TINYCC_COMMIT = "' + 'b' * 40 + '";\nrepo: "oven-sh/tinycc",\n'
                  'patches: ["patches/tinycc/z.patch", "patches/tinycc/a.patch"],').encode()
        first = b"--- tcc.h\n+++ tcc.h\n@@ -1 +1 @@\n-one\n+two\n"
        second = b"--- a/tcc.h\n+++ b/tcc.h\n@@ -1 +1 @@\n-two\n+three\n"
        with patch.object(materials, "upstream", side_effect=[package, webkit, tinycc, first, b"one\n", second]):
            pins, patches = materials.source_pins()
            self.assertEqual(pins["WebKit"], "a" * 40)
            self.assertEqual(materials.patch_series(pins["tinycc"], patches),
                             b"0 patches/tinycc/z.patch\n1 patches/tinycc/a.patch\n")


if __name__ == "__main__":
    unittest.main()
