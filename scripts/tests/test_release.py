"""Release boundaries: reproducible packaging, provenance, signing and upload."""

import base64
import gzip
import hashlib
import importlib.util
import io
import json
import os
from pathlib import Path
import shutil
import subprocess
import tarfile
import tempfile
import unittest
from unittest.mock import patch
from urllib.error import HTTPError


SPEC = importlib.util.spec_from_file_location("release", Path(__file__).parents[1] / "release.py")
release = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(release)

REPO = "gstenzel/nextcloud_mcp"
TAG = "v0.2.0"
COMMIT = "a" * 40
IMAGE_DIGEST = "sha256:" + "b" * 64


def source_files():
    return {
        "LICENSE": b"MIT License\n",
        "CHANGELOG.md": b"# 0.2.0\nPublic ExApp release\n",
        "README.md": b"# MCP Server\nSetup instructions\n",
        "appinfo/info.xml": b'''<?xml version="1.0" encoding="UTF-8"?>
<info><id>nc_mcp</id><name>MCP Server</name>
<summary>MCP access</summary><description>Nextcloud MCP integration.</description>
<version>0.2.0</version><licence>MIT</licence>
<dependencies><nextcloud min-version="35" max-version="35"/></dependencies>
<external-app><docker-install><registry>ghcr.io</registry>
<image>gstenzel/nextcloud_mcp</image><image-tag>main</image-tag>
</docker-install><routes><route><url>^/mcp$</url><access_level>PUBLIC</access_level>
</route></routes></external-app></info>''',
    }


def record_for(archive):
    return {
        "format": 1, "app_id": "nc_mcp", "repository": REPO,
        "tag": TAG, "version": "0.2.0", "commit": COMMIT,
        "image": "ghcr.io/" + REPO + ":0.2.0", "image_digest": IMAGE_DIGEST,
        "archive_sha256": hashlib.sha256(archive).hexdigest(), "workflow_run_id": 123,
    }


def successful_run():
    return {"head_sha": COMMIT, "event": "push", "path": ".github/workflows/ci.yml",
            "conclusion": "success", "status": "completed",
            "repository": {"full_name": REPO}, "head_repository": {"full_name": REPO}}


class PackageTests(unittest.TestCase):
    def test_strict_semantic_versions(self):
        for tag in ("v0.2.0", "v1.2.3-rc.1", "v1.0.0-0", "v1.0.0-2a"):
            self.assertEqual(release.version_from_tag(tag), tag[1:])
        for tag in ("0.2.0", "v01.2.0", "v1.2.3+build", "v1.0.0-01", "v1.0.0\n", "v1.0.0;echo bad", "v1.2", "v1.2.3-"):
            with self.subTest(tag=tag), self.assertRaises(release.ReleaseError):
                release.version_from_tag(tag)

    def test_source_manifest_errors_are_not_hidden(self):
        original = source_files()["appinfo/info.xml"]
        cases = (
            (b"<id>nc_mcp</id>", b"<id>nextcloud_mcp</id>"),
            (b"<version>0.2.0</version>", b"<version>0.2.1</version>"),
            (b"<name>MCP Server</name>", b"<name>Nextcloud MCP</name>"),
            (b"<image-tag>main</image-tag>", b"<image-tag>latest</image-tag>"),
            (b"<image-tag>main</image-tag>", b"<image-tag>0.1.0</image-tag>"),
            (b"gstenzel/nextcloud_mcp", b"someone/another_image"),
            (b'<nextcloud min-version="35" max-version="35"/>', b"<nextcloud/>"),
        )
        for before, after in cases:
            with self.subTest(replacement=after), self.assertRaises(release.ReleaseError):
                release.release_manifest(original.replace(before, after), TAG, REPO)

    def test_reproducible_archive_preserves_routes_and_does_not_change_source(self):
        with tempfile.TemporaryDirectory() as temporary:
            source = Path(temporary) / "source"
            original = source_files()
            for name, data in original.items():
                path = source / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(data)
            (source / ".env").write_text("SECRET=not-for-publication")
            output = Path(temporary) / "dist"
            first = release.package(source, output, TAG, REPO).read_bytes()
            os.utime(source / "LICENSE", (12345, 12345))
            second = release.package(source, output, TAG, REPO).read_bytes()
            self.assertEqual(first, second)
            self.assertEqual((source / "appinfo/info.xml").read_bytes(), original["appinfo/info.xml"])
            files = release.inspect_archive(first, TAG, REPO)
            self.assertEqual(set(files), set(release.FILES))
            self.assertIn(b"<image-tag>0.2.0</image-tag>", files["appinfo/info.xml"])
            self.assertIn(b"<routes>", files["appinfo/info.xml"])
            with tarfile.open(fileobj=io.BytesIO(first), mode="r:gz") as archive:
                for entry in archive:
                    self.assertTrue(entry.name.startswith("nc_mcp/"))
                    self.assertEqual((entry.uid, entry.gid, entry.mtime, entry.mode), (0, 0, 0, 0o644))

    def test_archive_rejects_moving_tag_and_wrong_root(self):
        files = source_files()
        with self.assertRaises(release.ReleaseError):
            release.inspect_archive(release.archive_bytes(files), TAG, REPO)
        files = release.staged_files(files, TAG, REPO)
        raw = io.BytesIO()
        with tarfile.open(fileobj=raw, mode="w:gz") as archive:
            for name, data in files.items():
                entry = tarfile.TarInfo("nextcloud_mcp/" + name)
                entry.size = len(data)
                archive.addfile(entry, io.BytesIO(data))
        with self.assertRaises(release.ReleaseError):
            release.inspect_archive(raw.getvalue(), TAG, REPO)

    def test_archive_rejects_links_traversal_duplicates_and_expansion(self):
        for name, link in (("nc_mcp/../escape", False), ("nc_mcp/LICENSE", True)):
            raw = io.BytesIO()
            with tarfile.open(fileobj=raw, mode="w:gz") as archive:
                entry = tarfile.TarInfo(name)
                if link:
                    entry.type = tarfile.SYMTYPE
                    entry.linkname = "/etc/passwd"
                    archive.addfile(entry)
                else:
                    entry.size = 1
                    archive.addfile(entry, io.BytesIO(b"x"))
            with self.assertRaises(release.ReleaseError):
                release.inspect_archive(raw.getvalue(), TAG, REPO)
        with self.assertRaises(release.ReleaseError):
            release.unpacked_archive(gzip.compress(b"a" * (release.MAX_UNPACKED + 1)))

    def test_rejects_xml_entities_and_symlink_source(self):
        with self.assertRaises(release.ReleaseError):
            release.parse_xml(b'<!DOCTYPE info [<!ENTITY x "hello">]><info>&x;</info>')
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            (root / "CHANGELOG.md").symlink_to("/etc/hosts")
            with self.assertRaises(release.ReleaseError):
                release.load_source(root)

    def test_partial_provenance_fails_before_output(self):
        with tempfile.TemporaryDirectory() as temporary:
            root = Path(temporary)
            for name, data in source_files().items():
                path = root / name
                path.parent.mkdir(parents=True, exist_ok=True)
                path.write_bytes(data)
            with self.assertRaises(release.ReleaseError):
                release.package(root, root / "out", TAG, REPO, commit=COMMIT)
            self.assertFalse((root / "out").exists())


class VerificationTests(unittest.TestCase):
    def setUp(self):
        self.source = source_files()
        self.archive = release.archive_bytes(release.staged_files(self.source, TAG, REPO))
        self.record = record_for(self.archive)
        self.run = successful_run()

    def github_mock(self, *, moved=False):
        record = self.record
        archive = self.archive
        source = self.source
        run = self.run

        class FakeGitHub:
            def __init__(self, repository):
                self.count = 0

            def tag_commit(self, tag):
                self.count += 1
                return "d" * 40 if moved and self.count > 1 else COMMIT

            def api(self, path):
                if path.startswith("/actions/runs/"):
                    return 200, run
                return 200, {"tag_name": TAG, "draft": False, "assets": [{"name": name} for name in release.names(TAG)]}

            def public_asset(self, tag, name):
                return json.dumps(record).encode() if name.endswith(".json") else archive

            def source(self, commit):
                return source

        return FakeGitHub

    def test_verifies_content_against_tag_and_image_without_executing_archive(self):
        with patch.object(release, "GitHub", self.github_mock()), patch.object(release, "check_image") as check:
            record, archive = release.verify(TAG, REPO)
        self.assertEqual(record, self.record)
        self.assertEqual(archive, self.archive)
        check.assert_called_once_with(REPO, "0.2.0", IMAGE_DIGEST, COMMIT)

    def test_rejects_wrong_workflow_commit_state_and_repository(self):
        failures = (
            {"head_sha": "c" * 40}, {"event": "pull_request"},
            {"path": ".github/workflows/unrelated.yml"}, {"conclusion": "failure"},
            {"status": "in_progress"}, {"head_repository": {"full_name": "other/repo"}},
        )
        for change in failures:
            self.run = {**successful_run(), **change}
            with self.subTest(change=change), patch.object(release, "GitHub", self.github_mock()), patch.object(release, "check_image") as check:
                with self.assertRaises(release.ReleaseError):
                    release.verify(TAG, REPO)
                check.assert_not_called()

    def test_rejects_tampered_asset_even_when_sidecar_hash_matches(self):
        changed = release.staged_files(self.source, TAG, REPO)
        changed["README.md"] = b"Different content from approved source\n"
        self.archive = release.archive_bytes(changed)
        self.record = record_for(self.archive)
        with patch.object(release, "GitHub", self.github_mock()), patch.object(release, "check_image") as check:
            with self.assertRaisesRegex(release.ReleaseError, "tagged commit"):
                release.verify(TAG, REPO)
            check.assert_not_called()

    def test_rejects_moved_tag(self):
        with patch.object(release, "GitHub", self.github_mock(moved=True)), patch.object(release, "check_image"):
            with self.assertRaisesRegex(release.ReleaseError, "changed during"):
                release.verify(TAG, REPO)

    def test_never_overwrites_existing_asset(self):
        class Existing:
            uploaded = False

            def __init__(self, repository):
                pass

            def tag_commit(self, tag):
                return COMMIT

            def api(self, *args, **kwargs):
                return 200, {"id": 1, "tag_name": TAG, "draft": False, "assets": [{"name": release.names(TAG)[0]}]}

            def public_asset(self, tag, name):
                return b"different existing asset"

            def upload(self, *args):
                Existing.uploaded = True

        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            archive_name, record_name = release.names(TAG)
            (directory / archive_name).write_bytes(self.archive)
            (directory / record_name).write_text(json.dumps(self.record))
            with patch.object(release, "GitHub", Existing):
                with self.assertRaisesRegex(release.ReleaseError, "never overwritten"):
                    release.attach(directory, TAG, REPO)
            self.assertFalse(Existing.uploaded)


class ImageTests(unittest.TestCase):
    def test_existing_version_image_cannot_be_overwritten(self):
        with patch.object(release, "request", return_value=(200, {}, b"existing image")):
            with self.assertRaisesRegex(release.ReleaseError, "refusing to overwrite"):
                release.guard_image(TAG, REPO)

    def test_only_explicit_missing_image_allows_a_first_build(self):
        responses = ((401, {}, b""), (200, {}, b'{"token":"anonymous-pull-token"}'), (404, {}, b""))
        with patch.object(release, "request", side_effect=responses) as request:
            release.guard_image(TAG, REPO)
            self.assertIn(404, request.call_args.kwargs["allowed"])
            self.assertEqual(request.call_args.kwargs["headers"]["Authorization"], "Bearer anonymous-pull-token")
        with patch.object(release, "request", return_value=(404, {}, b"")):
            release.guard_image(TAG, REPO)

    def test_image_guard_fails_closed_on_network_or_authentication_errors(self):
        for error in ("Network request failed", "Release service returned HTTP 403."):
            with self.subTest(error=error), patch.object(release, "request", side_effect=release.ReleaseError(error)):
                with self.assertRaises(release.ReleaseError):
                    release.guard_image(TAG, REPO)
        with patch.object(release, "request", side_effect=((401, {}, b""), (200, {}, b"{}"))):
            with self.assertRaisesRegex(release.ReleaseError, "anonymous pull token"):
                release.guard_image(TAG, REPO)

    def fixture(self, *, wrong_revision=False, missing_arm=False):
        blobs = {}
        manifests = []
        for arch in ("amd64",) if missing_arm else ("amd64", "arm64"):
            configuration = json.dumps({"architecture": arch, "os": "linux", "config": {"Labels": {
                "org.opencontainers.image.source": "https://github.com/" + REPO,
                "org.opencontainers.image.revision": "d" * 40 if wrong_revision else COMMIT,
                "org.opencontainers.image.version": "0.2.0",
            }}}).encode()
            config_digest = "sha256:" + hashlib.sha256(configuration).hexdigest()
            blobs["/blobs/" + config_digest] = configuration
            manifest = json.dumps({"config": {"digest": config_digest}, "layers": []}).encode()
            digest = "sha256:" + hashlib.sha256(manifest).hexdigest()
            blobs["/manifests/" + digest] = manifest
            manifests.append({"platform": {"os": "linux", "architecture": arch}, "digest": digest})
        index = json.dumps({"manifests": manifests}).encode()
        digest = "sha256:" + hashlib.sha256(index).hexdigest()

        def fake(url, **kwargs):
            if url.endswith("/manifests/0.2.0"):
                return 200, {}, index
            return 200, {}, blobs[url.removeprefix("https://ghcr.io/v2/" + REPO)]

        return digest, fake

    def test_checks_both_architectures_and_exact_content(self):
        digest, fake = self.fixture()
        with patch.object(release, "request", side_effect=fake):
            release.check_image(REPO, "0.2.0", digest, COMMIT)
            with self.assertRaisesRegex(release.ReleaseError, "CI digest"):
                release.check_image(REPO, "0.2.0", IMAGE_DIGEST, COMMIT)

    def test_rejects_wrong_commit_and_missing_platform(self):
        for values in ({"wrong_revision": True}, {"missing_arm": True}):
            digest, fake = self.fixture(**values)
            with self.subTest(values=values), patch.object(release, "request", side_effect=fake):
                with self.assertRaises(release.ReleaseError):
                    release.check_image(REPO, "0.2.0", digest, COMMIT)


class SigningTests(unittest.TestCase):
    @unittest.skipUnless(shutil.which("openssl"), "OpenSSL is needed for the real signature round trip")
    def test_sha512_signature_round_trip_with_disposable_test_key(self):
        with tempfile.TemporaryDirectory() as temporary:
            directory = Path(temporary)
            key = directory / "test.key"
            public = directory / "test.pub"
            subprocess.run(["openssl", "genpkey", "-algorithm", "RSA", "-pkeyopt", "rsa_keygen_bits:2048", "-out", str(key)], capture_output=True, check=True, timeout=30)
            subprocess.run(["openssl", "pkey", "-in", str(key), "-pubout", "-out", str(public)], capture_output=True, check=True, timeout=30)
            data = b"disposable test archive bytes"
            signature = directory / "test.sig"
            signature.write_bytes(base64.b64decode(release.sign(data, key.read_text())))
            result = subprocess.run(["openssl", "dgst", "-sha512", "-verify", str(public), "-signature", str(signature)], input=data, capture_output=True, timeout=30)
            self.assertEqual(result.returncode, 0)
            changed = subprocess.run(["openssl", "dgst", "-sha512", "-verify", str(public), "-signature", str(signature)], input=data + b"tampered", capture_output=True, timeout=30)
            self.assertNotEqual(changed.returncode, 0)

    def test_missing_credentials_do_not_make_publication_requests(self):
        with patch.dict(os.environ, {}, clear=True), patch.object(release, "verify") as verify:
            with self.assertRaises(release.ReleaseError):
                release.publish(TAG, REPO)
            verify.assert_not_called()

    def test_store_upload_failure_is_not_reported_as_success(self):
        archive = b"already verified archive"
        record = record_for(archive)
        with patch.dict(os.environ, {"APPSTORE_TOKEN": "synthetic-token", "APP_PRIVATE_KEY": "synthetic-key"}), patch.object(release, "verify", return_value=(record, archive)), patch.object(release, "sign", return_value="synthetic-signature"), patch.object(release, "request", side_effect=release.ReleaseError("Release service returned HTTP 403.")) as request:
            with self.assertRaisesRegex(release.ReleaseError, "403"):
                release.publish(TAG, REPO)
            payload = json.loads(request.call_args.kwargs["data"])
            self.assertEqual(payload["nightly"], False)
            self.assertEqual(payload["signature"], "synthetic-signature")
            self.assertEqual(payload["download"], "https://github.com/gstenzel/nextcloud_mcp/releases/download/v0.2.0/nc_mcp-0.2.0.tar.gz")

    def test_http_failure_does_not_echo_remote_body(self):
        class Opener:
            def open(self, *args, **kwargs):
                raise HTTPError("https://apps.nextcloud.com/api/v1/apps/releases", 403, "Forbidden", {}, io.BytesIO(b"synthetic-private-value"))

        with patch.object(release, "build_opener", return_value=Opener()):
            with self.assertRaises(release.ReleaseError) as error:
                release.request("https://apps.nextcloud.com/api/v1/apps/releases")
            self.assertNotIn("synthetic-private-value", str(error.exception))


if __name__ == "__main__":
    unittest.main()
