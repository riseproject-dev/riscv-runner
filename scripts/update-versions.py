#!/usr/bin/env python3
# SPDX-License-Identifier: MIT
"""
Fetch the latest runner-images release for each supported Ubuntu version,
extract package versions from its internal.ubuntuNN.json manifest, and
update the corresponding values in runner/images/docker-bake.hcl.

Entries in runner/images/versions-map.json with "per_os": true are written
to each OS block of OS_ARGS from that OS's manifest. Other entries are
written to COMMON_ARGS from the PRIMARY_OS manifest.

Entries with "python_build": true also get their _BUILD and _SHA256 (and
T_SHA256 with "freethreaded": true) from the newest matching release of
riseproject-dev/python-versions. If that OS has no build of the version
yet, the entry is left unchanged.

RUNNER_VERSION, RUNNER_BUILD and RUNNER_CHECKSUM come from the latest
release of riseproject-dev/github-actions-runner.
"""

import json
import os
import re
import sys
import urllib.request
from pathlib import Path

REPO = "actions/runner-images"
PYTHON_VERSIONS_REPO = "riseproject-dev/python-versions"
RUNNER_REPO = "riseproject-dev/github-actions-runner"
GITHUB_API = "https://api.github.com"
REPO_ROOT = Path(__file__).resolve().parent.parent
BAKE_FILE = REPO_ROOT / "runner" / "images" / "docker-bake.hcl"

# OS version -> runner-images release prefix
RELEASES = {
    "24.04": "ubuntu24",
    "26.04": "ubuntu26",
}
PRIMARY_OS = "24.04"


# ---------------------------------------------------------------------------
# GitHub API helpers
# ---------------------------------------------------------------------------

def github_get(path: str):
    """GET a GitHub API endpoint, returns parsed JSON."""
    url = f"{GITHUB_API}{path}"
    headers = {"Accept": "application/vnd.github+json"}
    if token := os.environ.get("GITHUB_TOKEN"):
        headers["Authorization"] = f"Bearer {token}"
    req = urllib.request.Request(url, headers=headers)
    with urllib.request.urlopen(req) as resp:
        return json.loads(resp.read())


def find_latest_release(prefix: str) -> dict | None:
    """Find the latest non-prerelease release whose tag starts with '<prefix>/'."""
    page = 1
    while page <= 10:
        releases = github_get(f"/repos/{REPO}/releases?per_page=30&page={page}")
        if not releases:
            break
        for rel in releases:
            if rel["prerelease"] or rel["draft"]:
                continue
            if rel["tag_name"].startswith(f"{prefix}/"):
                return rel
        page += 1
    return None


def find_json_asset_url(release: dict, prefix: str) -> str:
    """Return the browser_download_url for internal.<prefix>.json from a release."""
    name = f"internal.{prefix}.json"
    for asset in release.get("assets", []):
        if asset["name"] == name:
            return asset["browser_download_url"]
    # Fallback: construct URL from tag
    tag = release["tag_name"]
    encoded_tag = tag.replace("/", "%2F")
    return f"https://github.com/{REPO}/releases/download/{encoded_tag}/{name}"


def list_releases(repo: str) -> list:
    """Return every release of `repo`, newest first."""
    releases = []
    page = 1
    while batch := github_get(f"/repos/{repo}/releases?per_page=100&page={page}"):
        releases.extend(batch)
        page += 1
    return releases


def download_json(url: str) -> dict:
    """Download and parse a JSON file."""
    req = urllib.request.Request(url)
    with urllib.request.urlopen(req) as resp:
        return json.loads(resp.read())


# ---------------------------------------------------------------------------
# JSON manifest traversal
# ---------------------------------------------------------------------------

def extract_versions(node) -> dict:
    """
    Walk the runner-images JSON tree and build a flat lookup dict.

    Returns e.g.:
      "Cached Tools/Python"         -> ["3.10.20", "3.11.15", ...]
      "Project Management/Gradle"   -> "9.4.1"
      "Java"                        -> ["17.0.18+8", "21.0.10+7", ...]
    """

    def _walk(node, path: list, results: dict):
        if isinstance(node, list):
            for item in node:
                _walk(item, path, results)
            return
        if not isinstance(node, dict):
            return

        node_type = node.get("NodeType", "")

        if node_type == "ToolVersionNode":
            tool = node.get("ToolName", "")
            key = "/".join(path + [tool]) if path else tool
            results[key] = node.get("Version", "")

        elif node_type == "ToolVersionsListNode":
            tool = node.get("ToolName", "")
            key = "/".join(path + [tool]) if path else tool
            results[key] = node.get("Versions", [])

        elif node_type == "TableNode":
            # Java table: rows like "17.0.18+8 (default)|JAVA_HOME_17_X64"
            parent_key = "/".join(path) if path else "Table"
            parsed = []
            for row in node.get("Rows", []):
                ver = row.split("|")[0].strip()
                ver = re.sub(r"\s*\(.*?\)\s*$", "", ver)  # strip "(default)" etc.
                parsed.append(ver)
            results[parent_key] = parsed

        elif node_type == "HeaderNode":
            title = node.get("Title", "")
            _walk(node.get("Children", []), path + [title] if title else path, results)
            return  # don't recurse Children again below

        # Recurse Children for non-header nodes
        children = node.get("Children")
        if children is not None:
            _walk(children, path, results)

    results: dict = {}
    _walk(node, [], results)
    return results


# ---------------------------------------------------------------------------
# Bake file updater
# ---------------------------------------------------------------------------

def update_bake_value(lines: list, scope: str, name: str, new_value: str) -> bool:
    """
    Set `name = "..."` inside `scope` ("COMMON_ARGS" or "OS_ARGS/<os>").
    Edits `lines` in place; returns True if a change was made.
    """
    variable_re = re.compile(r'^variable\s+"(\w+)"')
    os_block_re = re.compile(r'^\s*"([\d.]+)"\s*=\s*\{')
    value_re = re.compile(rf'^(\s*{re.escape(name)}\s*=\s*")([^"]*)(".*)')

    current = None
    changed = False
    for i, line in enumerate(lines):
        if m := variable_re.match(line):
            current = m.group(1)
            continue
        if current == "OS_ARGS" and (m := os_block_re.match(line)):
            current = f"OS_ARGS/{m.group(1)}"
            continue
        if current and current.startswith("OS_ARGS/") and line.strip() == "}":
            current = "OS_ARGS"
            continue
        if current != scope:
            continue
        m = value_re.match(line.rstrip("\n"))
        if m and m.group(2) != new_value:
            lines[i] = f"{m.group(1)}{new_value}{m.group(3)}\n"
            changed = True
    return changed


# ---------------------------------------------------------------------------
# riseproject-dev/python-versions builds
# ---------------------------------------------------------------------------

def find_python_build(releases: list, version: str, os_version: str, freethreaded: bool) -> dict | None:
    """
    Return {"build", "sha256", "sha256t"} for the newest `<version>-<build>`
    release that has the riscv64 tarball(s) for `os_version`, or None.
    """
    tag_re = re.compile(rf"^{re.escape(version)}-(\d+)$")
    base = f"python-{version}-linux-{os_version}-riscv64"

    candidates = []
    for rel in releases:
        if rel["draft"] or not (m := tag_re.match(rel["tag_name"])):
            continue
        digests = {a["name"]: a.get("digest") or "" for a in rel.get("assets", [])}
        sha = digests.get(f"{base}.tar.gz", "")
        sha_t = digests.get(f"{base}-freethreaded.tar.gz", "")
        if not sha.startswith("sha256:"):
            continue
        if freethreaded and not sha_t.startswith("sha256:"):
            continue
        candidates.append((rel["created_at"], int(m.group(1)), sha, sha_t))

    if not candidates:
        return None
    _, build, sha, sha_t = max(candidates)
    return {
        "build": str(build),
        "sha256": sha.removeprefix("sha256:"),
        "sha256t": sha_t.removeprefix("sha256:"),
    }


# ---------------------------------------------------------------------------
# riseproject-dev/github-actions-runner builds
# ---------------------------------------------------------------------------

def find_runner_build(releases: list) -> dict | None:
    """
    Return {"version", "build", "checksum"} for the newest non-prerelease
    `v<version>-riscv64-<build>` release with a digest on its tarball, or None.
    """
    tag_re = re.compile(r"^v(\d+\.\d+\.\d+)-riscv64-(\d+)$")

    candidates = []
    for rel in releases:
        if rel["draft"] or rel["prerelease"] or not (m := tag_re.match(rel["tag_name"])):
            continue
        version, build = m.groups()
        digests = {a["name"]: a.get("digest") or "" for a in rel.get("assets", [])}
        checksum = digests.get(f"actions-runner-linux-riscv64-{version}.tar.gz", "")
        if not checksum.startswith("sha256:"):
            continue
        candidates.append((rel["created_at"], int(build), version, checksum))

    if not candidates:
        return None
    _, build, version, checksum = max(candidates)
    return {"version": version, "build": str(build), "checksum": checksum}


# ---------------------------------------------------------------------------
# Version resolution
# ---------------------------------------------------------------------------

def resolve_version(lookup: dict, entry: dict, os_version: str) -> str | None:
    """Resolve a version string from the extracted lookup dict for a mapping entry."""
    json_tool = entry["json_tool"]

    # Try with various prefixes the JSON tree might use
    value = None
    for prefix in ("", "Installed Software/", f"Ubuntu {os_version}/Installed Software/"):
        value = lookup.get(f"{prefix}{json_tool}")
        if value is not None:
            break

    if value is None:
        print(f"  WARNING: '{json_tool}' not found in manifest", file=sys.stderr)
        return None

    match_prefix = entry.get("match_prefix")

    if isinstance(value, list) and match_prefix:
        for v in value:
            if v.startswith(f"{match_prefix}.") or v.startswith(f"{match_prefix}+"):
                return v
            # Fallback: bare prefix match (e.g. major-only like "17")
            if v.startswith(match_prefix):
                return v
        print(f"  WARNING: no version matching '{match_prefix}' in {value}", file=sys.stderr)
        return None

    if isinstance(value, list):
        return value[0] if value else None

    if isinstance(value, str):
        return value

    print(f"  WARNING: unexpected type for '{json_tool}': {type(value)}", file=sys.stderr)
    return None


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------

def load_lookup(os_version: str) -> dict | None:
    prefix = RELEASES[os_version]
    print(f"Finding latest {prefix} release...")
    release = find_latest_release(prefix)
    if release is None:
        print(f"  WARNING: no non-prerelease {prefix}/* release found, skipping {os_version}", file=sys.stderr)
        return None
    print(f"  Found: {release['tag_name']}")
    print("  Downloading manifest...")
    manifest = download_json(find_json_asset_url(release, prefix))
    return extract_versions(manifest)


def main() -> int:
    lookups = {os_version: load_lookup(os_version) for os_version in RELEASES}
    if lookups[PRIMARY_OS] is None:
        raise RuntimeError(f"No manifest found for primary OS {PRIMARY_OS}")

    map_path = REPO_ROOT / "runner" / "images" / "versions-map.json"
    print(f"Loading mapping from {map_path.relative_to(REPO_ROOT)}")
    mapping = json.loads(map_path.read_text())

    python_releases = None

    lines = BAKE_FILE.read_text().splitlines(keepends=True)
    updates = []
    for entry in mapping:
        arg_name = entry["arg"]
        if entry.get("per_os"):
            targets = [(os_version, f"OS_ARGS/{os_version}") for os_version in RELEASES]
        else:
            targets = [(PRIMARY_OS, "COMMON_ARGS")]

        for os_version, scope in targets:
            lookup = lookups[os_version]
            if lookup is None:
                continue
            version = resolve_version(lookup, entry, os_version)
            if version is None:
                continue

            values = {arg_name: version}
            if entry.get("python_build"):
                if python_releases is None:
                    print(f"Listing {PYTHON_VERSIONS_REPO} releases...")
                    python_releases = list_releases(PYTHON_VERSIONS_REPO)
                freethreaded = entry.get("freethreaded", False)
                build = find_python_build(python_releases, version, os_version, freethreaded)
                if build is None:
                    print(f"  WARNING: no {PYTHON_VERSIONS_REPO} build of {version} for {os_version}, "
                          f"leaving {scope}.{arg_name} unchanged", file=sys.stderr)
                    continue
                prefix = arg_name.removesuffix("_VERSION")
                values[f"{prefix}_BUILD"] = build["build"]
                values[f"{prefix}_SHA256"] = build["sha256"]
                if freethreaded:
                    values[f"{prefix}T_SHA256"] = build["sha256t"]

            for name, value in values.items():
                if update_bake_value(lines, scope, name, value):
                    updates.append((name, value, scope))
                    print(f"  UPDATED {scope}.{name} -> {value}")
                else:
                    print(f"  (no change) {scope}.{name} = {value}")

    print(f"Listing {RUNNER_REPO} releases...")
    runner = find_runner_build(list_releases(RUNNER_REPO))
    if runner is None:
        print(f"  WARNING: no usable {RUNNER_REPO} release found", file=sys.stderr)
    else:
        for name, value in (("RUNNER_VERSION", runner["version"]),
                            ("RUNNER_BUILD", runner["build"]),
                            ("RUNNER_CHECKSUM", runner["checksum"])):
            if update_bake_value(lines, "COMMON_ARGS", name, value):
                updates.append((name, value, "COMMON_ARGS"))
                print(f"  UPDATED COMMON_ARGS.{name} -> {value}")
            else:
                print(f"  (no change) COMMON_ARGS.{name} = {value}")

    if updates:
        BAKE_FILE.write_text("".join(lines))
        print(f"\n{len(updates)} value(s) updated in {BAKE_FILE.relative_to(REPO_ROOT)}.")
    else:
        print("\nNo updates needed.")

    return 0


if __name__ == "__main__":
    sys.exit(main())
