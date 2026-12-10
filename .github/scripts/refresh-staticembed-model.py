#!/usr/bin/env python3
"""Refresh pinned Hugging Face static embedding model manifest and LICENSE revision."""

from __future__ import annotations

import hashlib
import json
import pathlib
import re
import urllib.request

MANIFEST_PATH = pathlib.Path("internal/conversation/staticembed/model/manifest.json")
LICENSE_PATH = pathlib.Path("internal/conversation/staticembed/model/LICENSE")
HF_API_BASE = "https://huggingface.co/api/models"
HF_RESOLVE_BASE = "https://huggingface.co"
HTTP_TIMEOUT_SECONDS = 120


def fetch_json(url: str) -> object:
    request = urllib.request.Request(url, headers={"User-Agent": "clyde-model-updater/1.0"})
    with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT_SECONDS) as response:
        return json.loads(response.read().decode("utf-8"))


def fetch_bytes(url: str) -> bytes:
    request = urllib.request.Request(url, headers={"User-Agent": "clyde-model-updater/1.0"})
    with urllib.request.urlopen(request, timeout=HTTP_TIMEOUT_SECONDS) as response:
        return response.read()


def main() -> None:
    manifest = json.loads(MANIFEST_PATH.read_text(encoding="utf-8"))
    repository = str(manifest["repository"])
    current_revision = str(manifest["revision"])

    model_info = fetch_json(f"{HF_API_BASE}/{repository}")
    if not isinstance(model_info, dict) or not isinstance(model_info.get("sha"), str):
        raise RuntimeError(f"unexpected Hugging Face model response for {repository}")

    latest_revision = model_info["sha"]
    if latest_revision == current_revision:
        print(f"{repository} already pinned at latest revision {current_revision}")
        return

    tree_items = fetch_json(f"{HF_API_BASE}/{repository}/tree/{latest_revision}")
    if not isinstance(tree_items, list):
        raise RuntimeError(f"unexpected Hugging Face tree response for {repository}@{latest_revision}")

    by_path: dict[str, dict[str, object]] = {}
    for entry in tree_items:
        if isinstance(entry, dict) and isinstance(entry.get("path"), str):
            by_path[entry["path"]] = entry

    updated_files: list[dict[str, object]] = []
    for file_entry in manifest["files"]:
        name = str(file_entry["name"])
        tree_entry = by_path.get(name)
        if tree_entry is None:
            raise RuntimeError(f"file {name} not found in {repository}@{latest_revision}")

        lfs = tree_entry.get("lfs")
        if isinstance(lfs, dict) and isinstance(lfs.get("oid"), str) and isinstance(tree_entry.get("size"), int):
            sha256_hex = lfs["oid"]
            size_bytes = tree_entry["size"]
        else:
            raw = fetch_bytes(f"{HF_RESOLVE_BASE}/{repository}/resolve/{latest_revision}/{name}")
            sha256_hex = hashlib.sha256(raw).hexdigest()
            size_bytes = len(raw)

        updated_files.append({"name": name, "sha256": sha256_hex, "bytes": size_bytes})

    manifest["revision"] = latest_revision
    manifest["files"] = updated_files
    MANIFEST_PATH.write_text(json.dumps(manifest, indent=2) + "\n", encoding="utf-8")

    if LICENSE_PATH.exists():
        license_text = LICENSE_PATH.read_text(encoding="utf-8")
        updated_license = re.sub(re.escape(current_revision), latest_revision, license_text)
        LICENSE_PATH.write_text(updated_license, encoding="utf-8")

    print(f"Updated {repository}: {current_revision} -> {latest_revision}")


if __name__ == "__main__":
    main()
