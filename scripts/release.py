#!/usr/bin/env python3
"""Build and publish the small, signed Nextcloud ExApp release archive.

Uses Python's standard library and OpenSSL. The container is published by CI;
this script packages metadata and never executes code from a selected release.
"""

from __future__ import annotations

import argparse
import base64
import gzip
import hashlib
import io
import json
import os
from pathlib import Path
import re
import subprocess
import sys
import tarfile
import tempfile
from urllib.error import HTTPError, URLError
from urllib.parse import quote, urlencode
from urllib.request import HTTPRedirectHandler, Request, build_opener
import xml.etree.ElementTree as ET


APP_ID = "nc_mcp"
FILES = ("CHANGELOG.md", "LICENSE", "README.md", "appinfo/info.xml")
MAX_ARCHIVE = 20 * 1024 * 1024
MAX_UNPACKED = 2 * 1024 * 1024
MAX_FILE = 512 * 1024
NUMBER = r"(?:0|[1-9][0-9]*)"
PRE = r"(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
VERSION = re.compile(rf"{NUMBER}\.{NUMBER}\.{NUMBER}(?:-{PRE}(?:\.{PRE})*)?\Z")
SHA = re.compile(r"(?:[a-f0-9]{40}|[a-f0-9]{64})\Z")
DIGEST = re.compile(r"sha256:[a-f0-9]{64}\Z")
REPOSITORY = re.compile(r"[A-Za-z0-9][A-Za-z0-9_.-]*/[A-Za-z0-9][A-Za-z0-9_.-]*\Z")


class ReleaseError(Exception):
    """An expected validation/network failure safe to display in CI."""


def require(condition: bool, message: str) -> None:
    if not condition:
        raise ReleaseError(message)


def version_from_tag(tag: str) -> str:
    require(tag.startswith("v") and bool(VERSION.fullmatch(tag[1:])), "Use an exact semantic-version tag, for example v0.2.0 (no build metadata).")
    return tag[1:]


def parse_xml(data: bytes) -> ET.Element:
    require(len(data) <= MAX_FILE, "info.xml is too large.")
    require(not re.search(br"<!\s*(?:DOCTYPE|ENTITY)\b", data, re.I), "XML declarations containing entities or DTDs are not allowed.")
    try:
        root = ET.fromstring(data)
    except ET.ParseError as error:
        raise ReleaseError("Invalid info.xml.") from error
    require(root.tag == "info", "Expected info.xml root <info>.")
    return root


def field(root: ET.Element, path: str) -> str:
    nodes = root.findall(path)
    require(len(nodes) == 1 and bool((nodes[0].text or "").strip()), f"Expected one non-empty {path} in info.xml.")
    return (nodes[0].text or "").strip()


def release_manifest(data: bytes, tag: str, repository: str, *, staged: bool = False) -> bytes:
    version = version_from_tag(tag)
    root = parse_xml(data)
    require(field(root, "id") == APP_ID, f"App ID must remain {APP_ID}; it is not the repository name.")
    require(field(root, "version") == version, "Git tag and info.xml version differ; update the source version before tagging.")
    require("nextcloud" not in field(root, "name").lower(), "The App Store display name must not contain Nextcloud.")
    field(root, "summary")
    field(root, "description")
    require("MIT" in [(node.text or "").strip() for node in root.findall("licence")], "The release must include its MIT license identifier.")
    require(len(root.findall("dependencies/nextcloud")) == 1, "Declare the supported Nextcloud versions.")
    dependency = root.find("dependencies/nextcloud")
    require(bool(dependency.get("min-version")) and bool(dependency.get("max-version")), "Set both minimum and maximum Nextcloud versions.")
    docker = "external-app/docker-install/"
    require(field(root, docker + "registry") == "ghcr.io", "The release image registry must be ghcr.io.")
    require(field(root, docker + "image") == repository.lower(), "The release image must belong to this GitHub repository.")
    image_tag = field(root, docker + "image-tag")
    require(image_tag == version or (not staged and image_tag == "main"), "The release image tag must equal the app version (only source manifests may use main).")
    root.find(docker + "image-tag").text = version
    return ET.tostring(root, encoding="utf-8", xml_declaration=True) + b"\n"


def load_source(source: Path) -> dict[str, bytes]:
    result = {}
    for name in FILES:
        path = source / name
        require(path.is_file() and not path.is_symlink(), f"Missing regular release file: {name}")
        data = path.read_bytes()
        require(0 < len(data) <= MAX_FILE, f"Invalid release file size: {name}")
        result[name] = data
    return result


def staged_files(source: dict[str, bytes], tag: str, repository: str) -> dict[str, bytes]:
    require(set(source) == set(FILES), "Unexpected release source files.")
    result = dict(source)
    result["appinfo/info.xml"] = release_manifest(source["appinfo/info.xml"], tag, repository)
    return result


def tar_bytes(files: dict[str, bytes]) -> bytes:
    output = io.BytesIO()
    with tarfile.open(fileobj=output, mode="w", format=tarfile.USTAR_FORMAT) as archive:
        for name in sorted(files):
            data = files[name]
            info = tarfile.TarInfo(f"{APP_ID}/{name}")
            info.size, info.mode, info.mtime = len(data), 0o644, 0
            info.uid = info.gid = 0
            info.uname = info.gname = ""
            archive.addfile(info, io.BytesIO(data))
    return output.getvalue()


def archive_bytes(files: dict[str, bytes]) -> bytes:
    output = io.BytesIO()
    with gzip.GzipFile(filename="", mode="wb", fileobj=output, mtime=0, compresslevel=9) as stream:
        stream.write(tar_bytes(files))
    return output.getvalue()


def unpacked_archive(data: bytes) -> bytes:
    require(0 < len(data) <= MAX_ARCHIVE, "Invalid release archive size.")
    try:
        with gzip.GzipFile(fileobj=io.BytesIO(data)) as stream:
            unpacked = stream.read(MAX_UNPACKED + 1)
        require(len(unpacked) <= MAX_UNPACKED, "The release archive expands beyond its permitted size.")
        return unpacked
    except (OSError, EOFError) as error:
        raise ReleaseError("Invalid gzip release archive.") from error


def inspect_archive(data: bytes, tag: str, repository: str) -> dict[str, bytes]:
    result = {}
    try:
        with tarfile.open(fileobj=io.BytesIO(unpacked_archive(data)), mode="r:") as archive:
            for entry in archive:
                require(entry.isfile() and entry.name in {f"{APP_ID}/{name}" for name in FILES}, "Unexpected archive entry, path or link.")
                require(entry.name not in result, "Duplicate archive entry.")
                require(0 < entry.size <= MAX_FILE, "Invalid archived file size.")
                stream = archive.extractfile(entry)
                require(stream is not None, "Missing archived file contents.")
                result[entry.name] = stream.read(MAX_FILE + 1)
    except tarfile.TarError as error:
        raise ReleaseError("Invalid tar release archive.") from error
    require(set(result) == {f"{APP_ID}/{name}" for name in FILES}, "Release archive must contain the complete nc_mcp metadata package.")
    release_manifest(result[f"{APP_ID}/appinfo/info.xml"], tag, repository, staged=True)
    return {name.removeprefix(APP_ID + "/"): value for name, value in result.items()}


def names(tag: str) -> tuple[str, str]:
    base = f"{APP_ID}-{version_from_tag(tag)}"
    return base + ".tar.gz", base + ".release.json"


def package(source: Path, output: Path, tag: str | None, repository: str,
            commit: str | None = None, image_digest: str | None = None,
            run_id: int | None = None) -> Path:
    original = load_source(source)
    tag = tag or "v" + field(parse_xml(original["appinfo/info.xml"]), "version")
    version = version_from_tag(tag)
    data = archive_bytes(staged_files(original, tag, repository))
    inspect_archive(data, tag, repository)
    archive_name, record_name = names(tag)
    record = None
    if any(value is not None for value in (commit, image_digest, run_id)):
        require(bool(SHA.fullmatch(commit or "")), "A complete Git commit is required for release provenance.")
        require(bool(DIGEST.fullmatch(image_digest or "")), "A SHA256 image digest is required for release provenance.")
        require(isinstance(run_id, int) and run_id > 0, "A GitHub Actions run ID is required for release provenance.")
        record = {
            "format": 1, "app_id": APP_ID, "repository": repository, "tag": tag,
            "version": version, "commit": commit, "image": f"ghcr.io/{repository.lower()}:{version}",
            "image_digest": image_digest, "archive_sha256": hashlib.sha256(data).hexdigest(),
            "workflow_run_id": run_id,
        }
    output.mkdir(parents=True, exist_ok=True)
    archive = output / archive_name
    archive.write_bytes(data)
    if record is not None:
        (output / record_name).write_text(json.dumps(record, sort_keys=True, indent=2) + "\n")
    return archive


class NoRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def request(url: str, *, method: str = "GET", headers: dict | None = None,
            data: bytes | None = None, limit: int = MAX_FILE,
            redirects: bool = False, allowed: tuple[int, ...] = (200,)) -> tuple[int, dict, bytes]:
    opener = build_opener() if redirects else build_opener(NoRedirect())
    request_headers = {"User-Agent": "nc-mcp-release", **(headers or {})}
    try:
        with opener.open(Request(url, method=method, headers=request_headers, data=data), timeout=30) as response:
            body = response.read(limit + 1)
            require(len(body) <= limit, "Remote response exceeds the release-tool size limit.")
            require(response.status in allowed, f"Unexpected HTTP {response.status} from release service.")
            return response.status, {key.lower(): value for key, value in response.headers.items()}, body
    except HTTPError as error:
        if error.code in allowed:
            return error.code, {key.lower(): value for key, value in error.headers.items()}, b""
        # Do not echo remote response bodies or authentication headers to CI logs.
        raise ReleaseError(f"Release service returned HTTP {error.code}.") from error
    except (URLError, TimeoutError) as error:
        raise ReleaseError("Could not reach the release service within its request deadline.") from error


def json_bytes(data: bytes) -> dict:
    try:
        result = json.loads(data)
    except (ValueError, UnicodeError) as error:
        raise ReleaseError("Invalid JSON from release service.") from error
    require(isinstance(result, dict), "Expected a release metadata object.")
    return result


class GitHub:
    def __init__(self, repository: str):
        require(bool(REPOSITORY.fullmatch(repository)), "Invalid GitHub repository name.")
        self.repository = repository
        self.token = os.environ.get("GITHUB_TOKEN", "")
        require(bool(self.token) and not re.search(r"\s", self.token), "GITHUB_TOKEN is required for GitHub release operations.")

    def api(self, path: str, data: dict | None = None, *, allowed=(200,)) -> tuple[int, dict]:
        require(path.startswith("/") and ".." not in path, "Invalid GitHub API path.")
        status, _, body = request(
            "https://api.github.com/repos/" + self.repository + path,
            method="POST" if data is not None else "GET",
            headers={"Authorization": "Bearer " + self.token, "Accept": "application/vnd.github+json", "Content-Type": "application/json"},
            data=json.dumps(data).encode() if data is not None else None, allowed=allowed,
        )
        return status, json_bytes(body) if body else {}

    def tag_commit(self, tag: str) -> str:
        version_from_tag(tag)
        _, ref = self.api("/git/ref/tags/" + quote(tag, safe=""))
        obj = ref.get("object", {})
        for _ in range(5):
            sha = obj.get("sha", "")
            require(bool(SHA.fullmatch(sha)), "Tag contains an invalid Git object ID.")
            if obj.get("type") == "commit":
                return sha
            require(obj.get("type") == "tag", "Release tag does not resolve to a commit.")
            _, annotated = self.api("/git/tags/" + sha)
            obj = annotated.get("object", {})
        raise ReleaseError("Release tag has too many annotated-tag layers.")

    def source(self, commit: str) -> dict[str, bytes]:
        result = {}
        for name in FILES:
            _, value = self.api("/contents/" + name + "?ref=" + commit)
            require(value.get("type") == "file" and value.get("encoding") == "base64", "Release source must be a regular UTF-8 repository file.")
            try:
                content = base64.b64decode(value["content"].replace("\n", ""), validate=True)
            except (KeyError, ValueError) as error:
                raise ReleaseError("Invalid repository file response.") from error
            require(0 < len(content) <= MAX_FILE, "Repository release file exceeds the size limit.")
            result[name] = content
        return result

    def public_asset(self, tag: str, name: str) -> bytes:
        url = asset_url(self.repository, tag, name)
        _, _, data = request(url, limit=MAX_FILE if name.endswith(".json") else MAX_ARCHIVE, redirects=True)
        return data

    def upload(self, release_id: int, name: str, data: bytes) -> None:
        require(isinstance(release_id, int) and release_id > 0, "Invalid GitHub release ID.")
        request(
            f"https://uploads.github.com/repos/{self.repository}/releases/{release_id}/assets?" + urlencode({"name": name}),
            method="POST", headers={"Authorization": "Bearer " + self.token, "Content-Type": "application/octet-stream"},
            data=data, allowed=(201,),
        )


def asset_url(repository: str, tag: str, name: str) -> str:
    require(bool(REPOSITORY.fullmatch(repository)), "Invalid GitHub repository name.")
    require(name in names(tag), "Unexpected release asset name.")
    return f"https://github.com/{repository}/releases/download/{quote(tag, safe='')}/{quote(name, safe='')}"


def read_record(data: bytes, tag: str, repository: str) -> dict:
    record = json_bytes(data)
    expected = {"format", "app_id", "repository", "tag", "version", "commit", "image", "image_digest", "archive_sha256", "workflow_run_id"}
    require(set(record) == expected, "Release provenance has unexpected or missing fields.")
    version = version_from_tag(tag)
    require(record["format"] == 1 and record["app_id"] == APP_ID and record["repository"] == repository and record["tag"] == tag and record["version"] == version, "Release provenance identity mismatch.")
    require(record["image"] == f"ghcr.io/{repository.lower()}:{version}", "Release provenance image mismatch.")
    require(bool(SHA.fullmatch(record["commit"])), "Release provenance commit is invalid.")
    require(bool(DIGEST.fullmatch(record["image_digest"])), "Release provenance image digest is invalid.")
    require(bool(re.fullmatch(r"[a-f0-9]{64}", record["archive_sha256"])), "Release archive hash is invalid.")
    require(type(record["workflow_run_id"]) is int and record["workflow_run_id"] > 0, "Release provenance run ID is invalid.")
    return record


def attach(directory: Path, tag: str, repository: str) -> None:
    archive_name, record_name = names(tag)
    archive = (directory / archive_name).read_bytes()
    record_data = (directory / record_name).read_bytes()
    record = read_record(record_data, tag, repository)
    inspect_archive(archive, tag, repository)
    require(hashlib.sha256(archive).hexdigest() == record["archive_sha256"], "Archive differs from release provenance.")
    github = GitHub(repository)
    require(github.tag_commit(tag) == record["commit"], "Release tag moved; refusing to attach assets.")
    status, release = github.api("/releases/tags/" + quote(tag, safe=""), allowed=(200, 404))
    if status == 404:
        _, release = github.api("/releases", {
            "tag_name": tag, "target_commitish": record["commit"], "name": "MCP Server " + record["version"],
            "body": f"Container: `{record['image']}`\n\nDigest: `{record['image_digest']}`\n\nThe attached archive is prepared for Nextcloud App Store submission. Store registration and submission are separate steps. See docs/release.md.",
            "draft": False, "prerelease": "-" in record["version"],
        }, allowed=(201,))
    require(release.get("tag_name") == tag and release.get("draft") is False, "Existing release has unexpected identity or is still a draft.")
    existing = {asset.get("name") for asset in release.get("assets", [])}
    for name, data in ((archive_name, archive), (record_name, record_data)):
        if name in existing:
            require(github.public_asset(tag, name) == data, f"Existing asset {name} differs; release assets are never overwritten.")
        else:
            github.upload(release["id"], name, data)
    require(github.tag_commit(tag) == record["commit"], "Release tag moved during upload; inspect the release before using it.")


def image_index(repository: str, version: str, *, allow_missing: bool = False) -> tuple[str, dict, bytes | None]:
    image = repository.lower()
    accept = ", ".join(("application/vnd.oci.image.index.v1+json", "application/vnd.docker.distribution.manifest.list.v2+json", "application/vnd.oci.image.manifest.v1+json", "application/vnd.docker.distribution.manifest.v2+json"))
    headers = {"Accept": accept}
    base = "https://ghcr.io/v2/" + image
    final_statuses = (200, 404) if allow_missing else (200,)
    status, _, content = request(base + "/manifests/" + version, headers=headers, allowed=(*final_statuses, 401))
    if status == 401:
        _, _, token_body = request("https://ghcr.io/token?" + urlencode({"service": "ghcr.io", "scope": "repository:" + image + ":pull"}))
        token_response = json_bytes(token_body)
        token = token_response.get("token") or token_response.get("access_token")
        require(isinstance(token, str) and bool(token) and not re.search(r"\s", token), "GHCR did not issue an anonymous pull token.")
        headers["Authorization"] = "Bearer " + token
        status, _, content = request(base + "/manifests/" + version, headers=headers, allowed=final_statuses)
    return base, headers, None if status == 404 else content


def guard_image(tag: str, repository: str) -> None:
    _, _, content = image_index(repository, version_from_tag(tag), allow_missing=True)
    require(content is None, "This version image already exists; refusing to overwrite it. Retry only failed jobs after an image was published, or prepare a new version.")


def check_image(repository: str, version: str, expected_digest: str, commit: str) -> None:
    base, headers, content = image_index(repository, version)
    require("sha256:" + hashlib.sha256(content).hexdigest() == expected_digest, "The versioned image tag no longer matches the CI digest.")
    index = json_bytes(content)
    found = set()
    for descriptor in index.get("manifests", []):
        platform = descriptor.get("platform", {})
        arch = platform.get("architecture")
        if platform.get("os") != "linux" or arch not in ("amd64", "arm64"):
            continue
        manifest_digest = descriptor.get("digest", "")
        require(bool(DIGEST.fullmatch(manifest_digest)), "Invalid image manifest digest.")
        _, _, manifest_body = request(base + "/manifests/" + manifest_digest, headers=headers)
        require("sha256:" + hashlib.sha256(manifest_body).hexdigest() == manifest_digest, "Image manifest content differs from its digest.")
        manifest = json_bytes(manifest_body)
        config_digest = manifest.get("config", {}).get("digest", "")
        require(bool(DIGEST.fullmatch(config_digest)), "Invalid image configuration digest.")
        # Blob redirects go to the registry's object storage. Do not send the
        # anonymous registry bearer across that redirect; fetch the public URL.
        status, response_headers, config_body = request(base + "/blobs/" + config_digest, headers=headers, allowed=(200, 302, 307))
        if status != 200:
            location = response_headers.get("location", "")
            require(location.startswith("https://"), "The image blob redirect must use HTTPS.")
            _, _, config_body = request(location, redirects=True)
        require("sha256:" + hashlib.sha256(config_body).hexdigest() == config_digest, "Image configuration differs from its digest.")
        config = json_bytes(config_body)
        labels = config.get("config", {}).get("Labels", {})
        require(labels.get("org.opencontainers.image.revision") == commit and labels.get("org.opencontainers.image.source") == "https://github.com/" + repository and labels.get("org.opencontainers.image.version") == version, "Image revision/source/version does not match the approved release commit.")
        require(config.get("architecture") == arch and config.get("os") == "linux", "Image platform differs from its index descriptor.")
        found.add(arch)
    require(found == {"amd64", "arm64"}, "The release image must be public for linux/amd64 and linux/arm64.")


def verify(tag: str, repository: str, output: Path | None = None) -> tuple[dict, bytes]:
    archive_name, record_name = names(tag)
    github = GitHub(repository)
    commit = github.tag_commit(tag)
    _, release = github.api("/releases/tags/" + quote(tag, safe=""))
    require(release.get("tag_name") == tag and release.get("draft") is False, "A public GitHub release is required.")
    assets = [asset.get("name") for asset in release.get("assets", [])]
    require(assets.count(archive_name) == 1 and assets.count(record_name) == 1, "Missing or ambiguous GitHub release assets.")
    record_data = github.public_asset(tag, record_name)
    record = read_record(record_data, tag, repository)
    require(record["commit"] == commit, "Release provenance and current tag commit differ.")
    _, run = github.api("/actions/runs/" + str(record["workflow_run_id"]))
    require(run.get("head_sha") == commit and run.get("event") == "push" and run.get("path") == ".github/workflows/ci.yml" and run.get("conclusion") == "success" and run.get("status") == "completed", "The exact release commit has no completed successful publishing workflow.")
    require(run.get("repository", {}).get("full_name") == repository and run.get("head_repository", {}).get("full_name") == repository, "The publishing run belongs to another repository.")
    archive = github.public_asset(tag, archive_name)
    require(hashlib.sha256(archive).hexdigest() == record["archive_sha256"], "Release archive hash differs from CI provenance.")
    inspect_archive(archive, tag, repository)
    expected = staged_files(github.source(commit), tag, repository)
    require(unpacked_archive(archive) == tar_bytes(expected), "Release archive does not match the files in the tagged commit.")
    check_image(repository, record["version"], record["image_digest"], commit)
    require(github.tag_commit(tag) == commit, "Release tag changed during verification.")
    if output is not None:
        output.mkdir(parents=True, exist_ok=True)
        (output / archive_name).write_bytes(archive)
        (output / record_name).write_bytes(record_data)
    return record, archive


def sign(archive: bytes, private_key: str) -> str:
    require(bool(private_key.strip()), "Set the APP_PRIVATE_KEY secret after obtaining the Nextcloud app certificate.")
    with tempfile.TemporaryDirectory(prefix="nc-mcp-sign-") as temporary:
        key = Path(temporary) / "app.key"
        descriptor = os.open(key, os.O_CREAT | os.O_EXCL | os.O_WRONLY, 0o600)
        with os.fdopen(descriptor, "w") as stream:
            stream.write(private_key)
        child_environment = {name: value for name, value in os.environ.items() if name not in {"APP_PRIVATE_KEY", "APPSTORE_TOKEN", "GITHUB_TOKEN"}}
        result = subprocess.run(["openssl", "dgst", "-sha512", "-sign", str(key)], input=archive, capture_output=True, timeout=30, env=child_environment)
        require(result.returncode == 0 and bool(result.stdout), "OpenSSL could not sign the archive; check the private-key secret.")
        return base64.b64encode(result.stdout).decode("ascii")


def publish(tag: str, repository: str) -> dict:
    token = os.environ.get("APPSTORE_TOKEN", "")
    private_key = os.environ.get("APP_PRIVATE_KEY", "")
    require(bool(token) and not re.search(r"\s", token), "Set APPSTORE_TOKEN after registering the app in the Nextcloud App Store.")
    require(bool(private_key.strip()), "Set APP_PRIVATE_KEY after obtaining the Nextcloud app certificate.")
    record, archive = verify(tag, repository)
    payload = {"download": asset_url(repository, tag, names(tag)[0]), "signature": sign(archive, private_key), "nightly": False}
    request("https://apps.nextcloud.com/api/v1/apps/releases", method="POST",
            headers={"Authorization": "Token " + token, "Content-Type": "application/json"},
            data=json.dumps(payload).encode(), allowed=(200, 201))
    return record


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repository", default=os.environ.get("GITHUB_REPOSITORY", "gstenzel/nextcloud_mcp"))
    commands = parser.add_subparsers(dest="command", required=True)
    package_parser = commands.add_parser("package", help="Prepare an unsigned metadata archive, without network or secrets")
    package_parser.add_argument("--source", type=Path, default=Path("."))
    package_parser.add_argument("--output", type=Path, default=Path("dist"))
    package_parser.add_argument("--tag", help="Must equal v + source XML version; omitted for local/main CI packaging checks")
    package_parser.add_argument("--commit")
    package_parser.add_argument("--image-digest")
    package_parser.add_argument("--run-id", type=int)
    attach_parser = commands.add_parser("attach", help="Attach prepared assets to a GitHub release, never replacing existing assets")
    attach_parser.add_argument("--tag", required=True)
    attach_parser.add_argument("--directory", type=Path, default=Path("dist"))
    guard_parser = commands.add_parser("guard-image", help="Refuse to overwrite an existing version image before a tag build")
    guard_parser.add_argument("--tag", required=True)
    verify_parser = commands.add_parser("verify", help="Verify tagged source, CI success, release archive and public image")
    verify_parser.add_argument("--tag", required=True)
    verify_parser.add_argument("--output", type=Path)
    publish_parser = commands.add_parser("publish", help="Verify, sign and submit an existing release to the Nextcloud App Store")
    publish_parser.add_argument("--tag", required=True)
    args = parser.parse_args(argv)
    try:
        require(bool(REPOSITORY.fullmatch(args.repository)), "Invalid GitHub repository name.")
        if args.command == "package":
            path = package(args.source, args.output, args.tag, args.repository, args.commit, args.image_digest, args.run_id)
            print(f"Prepared unsigned metadata archive: {path}")
        elif args.command == "attach":
            attach(args.directory, args.tag, args.repository)
            print(f"Release assets attached for {args.tag}; no App Store submission was made.")
        elif args.command == "guard-image":
            guard_image(args.tag, args.repository)
            print(f"Version image is absent; the first build may publish {args.tag}.")
        else:
            record = publish(args.tag, args.repository) if args.command == "publish" else verify(args.tag, args.repository, args.output)[0]
            verb = "Published to Nextcloud App Store" if args.command == "publish" else "Verified release for later App Store submission"
            print(f"{verb}: {record['tag']} ({record['commit']})")
            print(f"Image: {record['image']}@{record['image_digest']}")
        return 0
    except (ReleaseError, OSError, subprocess.SubprocessError, ValueError, TypeError, KeyError) as error:
        # Errors contain only bounded validation messages or local file paths,
        # never HTTP response bodies or the signing/API credentials.
        print(f"Release failed: {error}", file=sys.stderr)
        return 1


if __name__ == "__main__":
    raise SystemExit(main())
