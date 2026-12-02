#!/usr/bin/env python3
"""Verify a local release bundle and sign its exact manifest bytes offline."""

import argparse
import hashlib
import json
from pathlib import Path
import re
import subprocess
import tempfile


def unique_fields(pairs):
    fields = dict(pairs)
    if len(fields) != len(pairs):
        raise ValueError("duplicate field in manifest")
    return fields


def sign(root, expected_tag, expected_commit, key):
    manifest_path = root / "manifest.json"
    manifest_bytes = manifest_path.read_bytes()
    if len(manifest_bytes) > 64 << 10:
        raise ValueError("manifest exceeds the Agent size limit")
    manifest = json.loads(manifest_bytes, object_pairs_hook=unique_fields)
    if not isinstance(manifest, dict) or set(manifest) != {"version", "commit", "assets"}:
        raise ValueError("unexpected manifest fields")
    if not re.fullmatch(r"v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)", expected_tag):
        raise ValueError("expected a stable vMAJOR.MINOR.PATCH tag")
    if not re.fullmatch(r"[0-9a-f]{40}", expected_commit):
        raise ValueError("expected a full commit SHA")
    if (manifest["version"], manifest["commit"]) != (expected_tag, expected_commit):
        raise ValueError("manifest does not match the reviewed tag and commit")

    names = {
        "later-bender-agent-linux-amd64",
        "later-bender-agent-linux-arm64",
        "later-bender-agent-darwin-amd64",
        "later-bender-agent-darwin-arm64",
        "later-bender-agent-windows-amd64.exe",
    }
    assets = manifest["assets"]
    if len(assets) != len(names) or {asset["name"] for asset in assets} != names:
        raise ValueError("manifest must list one asset per supported platform")
    for asset in assets:
        if set(asset) != {"name", "url", "size", "sha256"}:
            raise ValueError("unexpected asset fields")
        name = asset["name"]
        expected_url = f"https://github.com/feliksyasnopolski/later_bender/releases/download/{expected_tag}/{name}"
        if asset["url"] != expected_url:
            raise ValueError(f"unexpected download URL for {name}")
        with (root / name).open("rb") as binary:
            data = binary.read((128 << 20) + 1)
        if type(asset["size"]) is not int or not 0 < len(data) <= 128 << 20 or len(data) != asset["size"]:
            raise ValueError(f"size mismatch or invalid size for {name}")
        if hashlib.sha256(data).hexdigest() != asset["sha256"]:
            raise ValueError(f"SHA-256 mismatch for {name}")

    public_key = subprocess.check_output(
        ["openssl", "pkey", "-in", key, "-pubout", "-outform", "DER"]
    )
    ed25519_prefix = bytes.fromhex("302a300506032b6570032100")
    if not public_key.startswith(ed25519_prefix) or len(public_key) != len(ed25519_prefix) + 32:
        raise ValueError("signing key must be Ed25519")
    # OpenSSL requires a file for Ed25519 one-shot signing. Sign the very bytes
    # inspected above, even if the original file changes during the operation.
    with tempfile.TemporaryDirectory() as temp:
        verified = Path(temp) / "manifest.json"
        verified.write_bytes(manifest_bytes)
        signature = subprocess.check_output(
            ["openssl", "pkeyutl", "-sign", "-rawin", "-inkey", key, "-in", verified]
        )
    (root / "manifest.json.sig").write_bytes(signature)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("bundle", type=Path, help="directory containing manifest.json and release binaries")
    parser.add_argument("tag", help="reviewed stable release tag")
    parser.add_argument("commit", help="reviewed full commit SHA")
    parser.add_argument("key", type=Path, help="offline Ed25519 private PEM file")
    args = parser.parse_args()
    try:
        sign(args.bundle, args.tag, args.commit, args.key)
    except (OSError, ValueError, KeyError, TypeError, subprocess.CalledProcessError) as error:
        parser.exit(1, f"sign-release: {error}\n")
