#!/usr/bin/env python3
import hashlib
import html
import json
import os
from pathlib import Path
import re
import shutil
from string import Template
import subprocess
import sys
import tempfile
from typing import Literal, overload
import urllib.error
import urllib.parse
import urllib.request


ROOT = Path(__file__).resolve().parent.parent
BASE_URL = os.environ["PAGE_URL"].rstrip("/") + "/openwrt"
SDK_RELEASE = os.environ["OPENWRT_RELEASE"]
if not re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", SDK_RELEASE):
    raise ValueError("OPENWRT_RELEASE must be a full SDK release, for example 25.12.6")
RELEASE = SDK_RELEASE.rsplit(".", 1)[0]
PACKAGES = {
    "updns": "updns",
    "luci-app-updns": "luci",
    "luci-i18n-updns-zh-cn": "luci",
}
PAGE_TEMPLATE = Path(__file__).with_name("pages.html")


def pages_digest() -> str:
    digest = hashlib.sha256(PAGE_TEMPLATE.read_bytes())
    digest.update(Path(__file__).read_bytes())
    return digest.hexdigest()


def format_size(size: int) -> str:
    if size < 1024 ** 2:
        return f"{size / 1024:.2f} KB"
    if size < 1024 ** 3:
        return f"{size / 1024 ** 2:.2f} MB"
    return f"{size / 1024 ** 3:.2f} GB"


def versions():
    result = {}
    for group, directory in (("updns", "updns"), ("luci", "luci-app-updns")):
        content = (ROOT / "openwrt" / directory / "Makefile").read_text()
        values = {}
        for field in ("PKG_VERSION", "PKG_RELEASE"):
            matches = re.findall(r"^" + field + r":=([A-Za-z0-9._+~-]+)$", content, re.M)
            if len(matches) != 1:
                raise ValueError(f"Expected one literal {field} in {directory}/Makefile")
            values[field] = matches[0]
        result[group] = values["PKG_VERSION"] + "-r" + values["PKG_RELEASE"]
    return result


@overload
def fetch(path: str, allow_missing: Literal[False] = False) -> bytes: ...


@overload
def fetch(path: str, allow_missing: Literal[True]) -> bytes | None: ...


def fetch(path: str, allow_missing: bool = False) -> bytes | None:
    try:
        with urllib.request.urlopen(BASE_URL + "/" + path, timeout=60) as response:
            return response.read()
    except urllib.error.HTTPError as error:
        if allow_missing and error.code == 404:
            error.close()
            return None
        raise


def verify_signature(data, signature, public_key):
    with tempfile.TemporaryDirectory() as directory:
        key_path = Path(directory) / "public.pem"
        signature_path = Path(directory) / "signature"
        key_path.write_bytes(public_key)
        signature_path.write_bytes(signature)
        subprocess.run(
            ["openssl", "dgst", "-sha256", "-verify", str(key_path),
             "-signature", str(signature_path)],
            input=data,
            stdout=subprocess.DEVNULL,
            check=True,
        )


def sign(data, key):
    return subprocess.check_output(["openssl", "dgst", "-sha256", "-sign", key], input=data)


def previous(public_key=None):
    data = fetch(RELEASE + "/manifest.json", allow_missing=True)
    if data is None:
        return None
    if public_key is not None:
        verify_signature(data, fetch(RELEASE + "/manifest.json.sig"), public_key)
    result = json.loads(data)
    if result["release"] != RELEASE:
        raise ValueError("Published manifest has an unexpected OpenWrt release")
    return result


def prepare():
    old = previous()
    current = versions()
    architectures = json.loads(os.environ["ARCHITECTURES"])
    if (
        not isinstance(architectures, list)
        or not architectures
        or "x86_64" not in architectures
        or any(not isinstance(arch, str) or not re.fullmatch(r"[a-z0-9_-]+", arch)
               for arch in architectures)
        or len(set(architectures)) != len(architectures)
    ):
        raise ValueError("Invalid architecture list")
    old_architectures = set(old["packages"]) if old else set()
    if old_architectures - set(architectures):
        raise ValueError("Published architectures missing from target list")
    sdk_changed = old is None or old.get("sdk_release") != SDK_RELEASE
    backend_changed = old is None or old["versions"]["updns"] != current["updns"]
    luci_changed = old is None or old["versions"]["luci"] != current["luci"]
    backend_architectures = [
        arch for arch in architectures
        if sdk_changed or backend_changed or arch not in old_architectures
    ]
    build_luci = sdk_changed or luci_changed
    build_source = old is None or backend_changed or not old.get("source")
    reuse_backend_source = bool(backend_architectures and old and not backend_changed)
    source_sha = ""
    if old and reuse_backend_source:
        if not old.get("source"):
            raise ValueError("Published backend source is missing; increase the backend version")
        source_sha = old["source"]["sha256"]
    if source_sha and not re.fullmatch(r"[a-f0-9]{64}", source_sha):
        raise ValueError("Invalid published backend source checksum")
    build = bool(backend_architectures or build_luci or build_source)
    page_data = fetch("pages.json", allow_missing=True)
    published_pages = (
        json.loads(page_data)["pages_sha256"] if page_data is not None
        else old.get("pages_sha256") if old else None
    )
    changed = build or published_pages != pages_digest()
    with open(os.environ["GITHUB_OUTPUT"], "a") as output:
        output.write(f"publish={'true' if changed else 'false'}\n")
        output.write(f"build={'true' if build else 'false'}\n")
        output.write(f"backend_architectures={json.dumps(backend_architectures, separators=(',', ':'))}\n")
        output.write(f"build_backend={'true' if backend_architectures else 'false'}\n")
        output.write(f"build_luci={'true' if build_luci else 'false'}\n")
        output.write(f"build_source={'true' if build_source else 'false'}\n")
        output.write(f"reuse_backend_source={'true' if reuse_backend_source else 'false'}\n")
        output.write(f"source_sha256={source_sha}\n")
    print("Package versions:", current)
    print("SDK release:", SDK_RELEASE)
    print("Published versions:", old["versions"] if old else "none")


def release_registry(data: bytes) -> list[str]:
    releases = json.loads(data)["releases"]
    if (
        not isinstance(releases, list)
        or any(not isinstance(release, str) or not re.fullmatch(r"[0-9]+\.[0-9]+", release)
               for release in releases)
        or len(set(releases)) != len(releases)
    ):
        raise ValueError("Invalid release registry")
    return releases


def write_package_index(directory: Path, arch: str, packages: dict[str, str]) -> None:
    index = {"version": 2, "architecture": arch, "packages": packages}
    (directory / "index.json").write_text(json.dumps(index, indent=2) + "\n", encoding="utf-8")


def restore_release(output: Path, release: str, public_key: bytes) -> dict:
    data = fetch(f"{release}/manifest.json")
    signature = fetch(f"{release}/manifest.json.sig")
    verify_signature(data, signature, public_key)
    retained = json.loads(data)
    if (
        retained["release"] != release
        or retained["public_key_sha256"] != hashlib.sha256(public_key).hexdigest()
    ):
        raise ValueError(f"Invalid manifest for {release}")
    release_dir = output / release
    release_dir.mkdir()
    (release_dir / "manifest.json").write_bytes(data)
    (release_dir / "manifest.json.sig").write_bytes(signature)
    for arch, entries in retained["packages"].items():
        if not re.fullmatch(r"[a-z0-9_-]+", arch):
            raise ValueError(f"Invalid architecture: {arch}")
        directory = release_dir / arch
        directory.mkdir()
        index = fetch(f"{release}/{arch}/packages.adb")
        if "indexes" in retained:
            expected = retained["indexes"].get(arch)
            if not isinstance(expected, str) or not re.fullmatch(r"[a-f0-9]{64}", expected):
                raise ValueError(f"Invalid index checksum in manifest: {release}/{arch}")
            if hashlib.sha256(index).hexdigest() != expected:
                raise ValueError(f"Published index checksum mismatch: {release}/{arch}")
        else:
            print(f"Warning: legacy manifest has no index checksum: {release}/{arch}", file=sys.stderr)
        (directory / "packages.adb").write_bytes(index)
        package_versions = {}
        for name, group in PACKAGES.items():
            entry = entries[name]
            filename = entry["filename"]
            if filename != f"{name}-{retained['versions'][group]}.apk" or "/" in filename:
                raise ValueError("Invalid retained package filename")
            package = fetch(f"{release}/{arch}/{filename}")
            if hashlib.sha256(package).hexdigest() != entry["sha256"]:
                raise ValueError(f"Published package checksum mismatch: {filename}")
            (directory / filename).write_bytes(package)
            package_versions[name] = retained["versions"][group]
        write_package_index(directory, arch, package_versions)
    source = retained.get("source")
    if source is not None:
        filename = source.get("filename") if isinstance(source, dict) else None
        digest = source.get("sha256") if isinstance(source, dict) else None
        expected = f"updns-{retained['versions']['updns']}.tar.gz"
        if (
            filename != expected
            or not isinstance(filename, str)
            or not re.fullmatch(r"updns-[A-Za-z0-9._+~-]+\.tar\.gz", filename)
            or not isinstance(digest, str)
            or not re.fullmatch(r"[a-f0-9]{64}", digest)
        ):
            raise ValueError(f"Invalid source archive entry for {release}")
        source_data = fetch(f"{release}/source/{filename}")
        if hashlib.sha256(source_data).hexdigest() != digest:
            raise ValueError(f"Published source archive checksum mismatch: {filename}")
        source_directory = release_dir / "source"
        source_directory.mkdir()
        (source_directory / filename).write_bytes(source_data)
    return retained


def write_page_state(output: Path, key: str) -> None:
    data = (json.dumps({"pages_sha256": pages_digest()}) + "\n").encode()
    (output / "pages.json").write_bytes(data)
    (output / "pages.json.sig").write_bytes(sign(data, key))


def update_pages() -> None:
    key = os.environ["APK_KEY"]
    site = Path(os.environ["OUTPUT_DIR"])
    output = site / "openwrt"
    public_key = subprocess.check_output(["openssl", "pkey", "-in", key, "-pubout"])
    if fetch("signing.pem") != public_key:
        raise ValueError("Signing key changed; refusing to replace the trusted repository")
    data = fetch("releases.json")
    signature = fetch("releases.json.sig")
    verify_signature(data, signature, public_key)
    releases = release_registry(data)
    if RELEASE not in releases:
        raise ValueError("Current release is not published; package build is required")
    output.mkdir(parents=True, exist_ok=True)
    (output / "signing.pem").write_bytes(public_key)
    (output / "releases.json").write_bytes(data)
    (output / "releases.json.sig").write_bytes(signature)
    current = versions()
    for release in releases:
        retained = restore_release(output, release, public_key)
        if release == RELEASE and (
            retained["versions"] != current or retained.get("sdk_release") != SDK_RELEASE
        ):
            raise ValueError("Published packages changed; package build is required")
    write_page_state(output, key)
    generate_indexes(site)


def publish():
    old = previous()
    current = versions()
    apk = os.environ["APK_TOOL"]
    key = os.environ["APK_KEY"]
    site = Path(os.environ["OUTPUT_DIR"])
    output = site / "openwrt"
    inputs = Path(os.environ["INPUT_DIR"])
    architectures = json.loads(os.environ["ARCHITECTURES"])
    public_key = subprocess.check_output(["openssl", "pkey", "-in", key, "-pubout"])
    key_digest = hashlib.sha256(public_key).hexdigest()
    registry_data = fetch("releases.json", allow_missing=True)
    if registry_data is None:
        if old is not None or fetch("signing.pem", allow_missing=True) is not None:
            raise ValueError("Existing repository has no release registry")
        releases = []
    else:
        releases = release_registry(registry_data)
        if fetch("signing.pem") != public_key:
            raise ValueError("Signing key changed; refusing to replace the trusted repository")
        verify_signature(registry_data, fetch("releases.json.sig"), public_key)
        if (RELEASE in releases) != (old is not None):
            raise ValueError("Release registry and published manifest do not match")
        if old is not None:
            old = previous(public_key)
            if old is None:
                raise ValueError("Published manifest disappeared")

    if old:
        if old["public_key_sha256"] != key_digest:
            raise ValueError("Signing key changed; refusing to replace the trusted repository")
        expected_source_sha = os.environ.get("EXPECTED_BACKEND_SOURCE_SHA256", "")
        if expected_source_sha and old.get("source", {}).get("sha256") != expected_source_sha:
            raise ValueError("Backend build source does not match signed published manifest")
        if set(old["packages"]) - set(architectures):
            raise ValueError("Published architectures missing from target list")
        for group, new in current.items():
            comparison = subprocess.check_output(
                [apk, "version", "-t", old["versions"][group], new], text=True
            ).strip()
            if comparison != ("=" if old["versions"][group] == new else "<"):
                raise ValueError(f"Package version cannot go backwards: {group}")

    output.mkdir(parents=True, exist_ok=True)
    (output / "signing.pem").write_bytes(public_key)
    for release in releases:
        if release == RELEASE:
            continue
        restore_release(output, release, public_key)
    manifest = {
        "release": RELEASE,
        "sdk_release": SDK_RELEASE,
        "versions": current,
        "public_key_sha256": key_digest,
        "pages_sha256": pages_digest(),
        "packages": {},
        "indexes": {},
    }
    source_filename = f"updns-{current['updns']}.tar.gz"
    source_directory = output / RELEASE / "source"
    source_directory.mkdir(parents=True)
    source_destination = source_directory / source_filename
    if old and old["versions"]["updns"] == current["updns"] and old.get("source"):
        entry = old["source"]
        if entry["filename"] != source_filename:
            raise ValueError("Published source filename does not match its version")
        data = fetch(f"{RELEASE}/source/{source_filename}")
        if hashlib.sha256(data).hexdigest() != entry["sha256"]:
            raise ValueError("Published source archive checksum mismatch")
        source_destination.write_bytes(data)
    else:
        source_matches = list(inputs.rglob(source_filename))
        if len(source_matches) != 1:
            raise ValueError(
                f"Expected one source archive {source_filename}, found {len(source_matches)}"
            )
        shutil.copyfile(source_matches[0], source_destination)
    manifest["source"] = {
        "filename": source_filename,
        "sha256": hashlib.sha256(source_destination.read_bytes()).hexdigest(),
    }
    for arch in architectures:
        if not re.fullmatch(r"[a-z0-9_-]+", arch):
            raise ValueError(f"Invalid architecture: {arch}")
        directory = output / RELEASE / arch
        directory.mkdir(parents=True)
        manifest["packages"][arch] = {}
        package_versions = {}
        for name, group in PACKAGES.items():
            filename = f"{name}-{current[group]}.apk"
            destination = directory / filename
            if (
                old
                and old.get("sdk_release") == SDK_RELEASE
                and old["versions"][group] == current[group]
                and (arch in old["packages"] or group == "luci")
            ):
                old_arch = arch if arch in old["packages"] else sorted(old["packages"])[0]
                entry = old["packages"][old_arch][name]
                if entry["filename"] != filename:
                    raise ValueError("Published package filename does not match its version")
                data = fetch(f"{RELEASE}/{old_arch}/{filename}")
                if hashlib.sha256(data).hexdigest() != entry["sha256"]:
                    raise ValueError(f"Published package checksum mismatch: {filename}")
                destination.write_bytes(data)
            else:
                build_arch = arch if group == "updns" else "luci"
                matches = list((inputs / build_arch).rglob(filename))
                if len(matches) != 1:
                    raise ValueError(f"Expected one {filename} for {build_arch}, found {len(matches)}")
                shutil.copyfile(matches[0], destination)
            metadata = json.loads(subprocess.check_output(
                [apk, "adbdump", "--format", "json", str(destination)]
            ))["info"]
            expected_arch = arch if group == "updns" else "noarch"
            if (metadata["name"], metadata["version"], metadata["arch"]) != (
                name, current[group], expected_arch
            ):
                raise ValueError(f"Incorrect package metadata: {filename}")
            package_versions[name] = metadata["version"]
            manifest["packages"][arch][name] = {
                "filename": filename,
                "sha256": hashlib.sha256(destination.read_bytes()).hexdigest(),
            }
        subprocess.run(
            [apk, "mkndx", "--root", str(output.resolve()), "--keys-dir", str(output.resolve()),
             "--allow-untrusted", "--sign", key, "--output", "packages.adb",
             *[entry["filename"] for entry in manifest["packages"][arch].values()]],
            cwd=directory,
            check=True,
        )
        manifest["indexes"][arch] = hashlib.sha256((directory / "packages.adb").read_bytes()).hexdigest()
        write_package_index(directory, arch, package_versions)
    manifest_data = (json.dumps(manifest, indent=2) + "\n").encode()
    (output / RELEASE / "manifest.json").write_bytes(manifest_data)
    (output / RELEASE / "manifest.json.sig").write_bytes(sign(manifest_data, key))
    registry_data = (json.dumps({"releases": sorted(set(releases + [RELEASE]))}, indent=2) + "\n").encode()
    (output / "releases.json").write_bytes(registry_data)
    (output / "releases.json.sig").write_bytes(sign(registry_data, key))
    write_page_state(output, key)
    generate_indexes(site)


def generate_indexes(site: Path) -> None:
    template = Template(PAGE_TEMPLATE.read_text(encoding="utf-8"))
    directories = [site, *sorted(path for path in site.rglob("*") if path.is_dir())]
    for directory in directories:
        files = sorted(
            path for path in directory.iterdir()
            if path.is_file() and path.name != "index.html"
        )
        checksums = {
            path.name: hashlib.sha256(path.read_bytes()).hexdigest() for path in files
        }
        parts = ["updns", *directory.relative_to(site).parts]
        title = "Home / " + " / ".join(parts)
        breadcrumb = ['<a href="https://downloads.garinasset.com/">Home</a>']
        for index, part in enumerate(parts):
            href = "../" * (len(parts) - index - 1) or "./"
            current = ' aria-current="page"' if index == len(parts) - 1 else ""
            breadcrumb.append(f'<a href="{href}"{current}>{html.escape(part)}</a>')
        parent = "https://downloads.garinasset.com/" if directory == site else "../"
        rows = [
            f'<li><a class="file-link" href="{parent}" aria-label="Parent directory">'
            '<i class="fa-solid fa-level-up-alt file-icon" aria-hidden="true"></i>'
            '<span class="col-name">..</span><span class="col-size">&mdash;</span>'
            '<span class="col-sha">&mdash;</span></a></li>'
        ]
        for path in sorted(directory.iterdir(), key=lambda path: (not path.is_dir(), path.name)):
            if path.name == "index.html":
                continue
            is_directory = path.is_dir()
            name = path.name
            href = html.escape(urllib.parse.quote(name, safe="") + ("/" if is_directory else ""), quote=True)
            size = "&mdash;" if is_directory else format_size(path.stat().st_size)
            checksum = checksums.get(name, "&mdash;")
            icon = "fa-folder" if is_directory else "fa-file"
            rows.append(
                f'<li><a class="file-link" href="{href}">'
                f'<i class="fa-solid {icon} file-icon" aria-hidden="true"></i>'
                f'<span class="col-name" title="{html.escape(name, quote=True)}">{html.escape(name)}</span>'
                f'<span class="col-size">{size}</span>'
                f'<span class="col-sha">{checksum}</span></a></li>'
            )
        (directory / "index.html").write_text(
            template.substitute(
                title=html.escape(title),
                breadcrumb=" / ".join(breadcrumb),
                rows="\n".join(rows),
            ),
            encoding="utf-8",
        )


if __name__ == "__main__":
    if sys.argv[1:] == ["prepare"]:
        prepare()
    elif sys.argv[1:] == ["publish"]:
        publish()
    elif sys.argv[1:] == ["update-pages"]:
        update_pages()
    else:
        raise SystemExit("Usage: openwrt-repository.py prepare|publish|update-pages")
