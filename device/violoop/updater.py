"""Device updates from GitHub Releases, verified, with automatic rollback.

Release assets (tag `device-vX.Y.Z`, built by .github/workflows/device-release.yml):
  violoop-device-X.Y.Z.tar.gz   runtime + UI + OS overlay + VERSION + manifest.json
  SHA256SUMS                    sha256 of every asset
  SHA256SUMS.sig                ECDSA P-256 / SHA-256 signature (DER) of SHA256SUMS

Flow: check -> download -> verify signature + hash -> unpack to
/opt/violoop/releases/X.Y.Z -> `violoop-update-apply@X.Y.Z` (root, see
os/overlay/usr/local/sbin/violoop-update-apply) flips /opt/violoop/current,
restarts, health-checks, and rolls back to the previous release on failure.
"""
from __future__ import annotations

import argparse
import asyncio
import hashlib
import json
import logging
import os
import re
import shutil
import subprocess
import tarfile
import time
from pathlib import Path

import httpx
from cryptography.exceptions import InvalidSignature
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec

from . import __version__

log = logging.getLogger("violoop.update")
_VER = re.compile(r"^(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?$")


def parse_version(v: str) -> tuple:
    m = _VER.match(v.strip().lstrip("v"))
    if not m:
        return (-1,)
    major, minor, patch, pre = m.groups()
    # a release sorts after its pre-releases: 1.2.0-rc1 < 1.2.0
    return (int(major), int(minor), int(patch), 0 if pre else 1, pre or "")


def is_newer(candidate: str, current: str) -> bool:
    return parse_version(candidate) > parse_version(current)


def verify_signature(pubkey_pem: bytes, data: bytes, signature: bytes) -> bool:
    key = serialization.load_pem_public_key(pubkey_pem)
    if not isinstance(key, ec.EllipticCurvePublicKey):
        raise ValueError("update public key must be ECDSA P-256")
    try:
        key.verify(signature, data, ec.ECDSA(hashes.SHA256()))
        return True
    except InvalidSignature:
        return False


def parse_sums(text: str) -> dict[str, str]:
    out = {}
    for line in text.splitlines():
        parts = line.strip().split()
        if len(parts) == 2 and re.fullmatch(r"[0-9a-f]{64}", parts[0]):
            out[parts[1].lstrip("*")] = parts[0]
    return out


def sha256_file(p: Path) -> str:
    h = hashlib.sha256()
    with p.open("rb") as f:
        for chunk in iter(lambda: f.read(1 << 20), b""):
            h.update(chunk)
    return h.hexdigest()


def verify_bundle(dir_: Path, bundle_name: str, pubkey_pem: bytes) -> None:
    """Raises ValueError unless SHA256SUMS is signed by our key and the bundle matches it."""
    sums = (dir_ / "SHA256SUMS").read_bytes()
    sig = (dir_ / "SHA256SUMS.sig").read_bytes()
    if not verify_signature(pubkey_pem, sums, sig):
        raise ValueError("bad signature on SHA256SUMS")
    expected = parse_sums(sums.decode()).get(bundle_name)
    if not expected:
        raise ValueError(f"{bundle_name} not listed in SHA256SUMS")
    if sha256_file(dir_ / bundle_name) != expected:
        raise ValueError("checksum mismatch")


def safe_extract(tar_path: Path, dest: Path) -> None:
    dest = dest.resolve()
    with tarfile.open(tar_path, "r:gz") as tf:
        for m in tf.getmembers():
            target = (dest / m.name).resolve()
            if not str(target).startswith(str(dest) + os.sep) and target != dest:
                raise ValueError(f"unsafe path in bundle: {m.name}")
            if m.issym() or m.islnk():
                link = (target.parent / m.linkname).resolve()
                if not str(link).startswith(str(dest) + os.sep):
                    raise ValueError(f"unsafe link in bundle: {m.name}")
            if m.isdev():
                raise ValueError(f"device node in bundle: {m.name}")
        tf.extractall(dest, filter="data") if hasattr(tarfile, "data_filter") else tf.extractall(dest)


class Updater:
    def __init__(self, cfg: dict, data_dir: Path, bus=None) -> None:
        self.cfg = cfg
        self.bus = bus
        self.dir = data_dir / "updates"
        self.dir.mkdir(parents=True, exist_ok=True)
        self.status_file = data_dir / "update-status.json"
        self.state: dict = {"current": __version__, "state": "idle", "available": None, "error": None,
                            "checked": None, "notes": "", "progress": 0}
        try:
            prev = json.loads(self.status_file.read_text())
            self.state.update({k: prev[k] for k in ("available", "notes", "checked") if k in prev})
        except (OSError, ValueError):
            pass
        result = data_dir / "update-result.json"  # written by violoop-update-apply
        if result.exists():
            try:
                self.state["last_result"] = json.loads(result.read_text())
            except ValueError:
                pass
        self.state["current"] = __version__

    def _set(self, **kw) -> None:
        self.state.update(kw)
        try:
            tmp = self.status_file.with_suffix(".tmp")
            tmp.write_text(json.dumps(self.state))
            tmp.replace(self.status_file)
        except OSError:
            pass
        if self.bus:
            self.bus.publish("update.status", status=self.state)

    async def check(self) -> dict | None:
        url = f"https://api.github.com/repos/{self.cfg['repo']}/releases?per_page=30"
        self._set(state="checking", error=None)
        try:
            async with httpx.AsyncClient(timeout=20, follow_redirects=True) as c:
                r = await c.get(url, headers={"Accept": "application/vnd.github+json", "User-Agent": "violoop-device"})
                r.raise_for_status()
                releases = r.json()
        except (httpx.HTTPError, ValueError) as e:
            self._set(state="offline", error=f"update check failed: {e.__class__.__name__}", checked=time.time())
            return None
        prefix = self.cfg["tag_prefix"]
        best = None
        for rel in releases:
            tag = rel.get("tag_name", "")
            if rel.get("draft") or rel.get("prerelease") or not tag.startswith(prefix):
                continue
            ver = tag[len(prefix):]
            if best is None or is_newer(ver, best["version"]):
                best = {"version": ver, "notes": rel.get("body") or "", "assets": {
                    a["name"]: a["browser_download_url"] for a in rel.get("assets", [])}}
        if best and is_newer(best["version"], __version__):
            self._set(state="available", available=best["version"], notes=best["notes"], checked=time.time())
            return best
        self._set(state="up-to-date", available=None, notes="", checked=time.time())
        return None

    async def download_and_stage(self, rel: dict) -> Path:
        ver = rel["version"]
        bundle = f"violoop-device-{ver}.tar.gz"
        need = [bundle, "SHA256SUMS", "SHA256SUMS.sig"]
        missing = [n for n in need if n not in rel["assets"]]
        if missing:
            raise ValueError(f"release is missing assets: {missing}")
        work = self.dir / ver
        work.mkdir(parents=True, exist_ok=True)
        self._set(state="downloading", progress=0)
        async with httpx.AsyncClient(timeout=httpx.Timeout(60, connect=10), follow_redirects=True) as c:
            for name in need:
                part = work / (name + ".part")
                async with c.stream("GET", rel["assets"][name], headers={"User-Agent": "violoop-device"}) as r:
                    r.raise_for_status()
                    total = int(r.headers.get("content-length", 0))
                    done = 0
                    with part.open("wb") as f:
                        async for chunk in r.aiter_bytes(1 << 16):
                            f.write(chunk)
                            done += len(chunk)
                            if name == bundle and total:
                                self.state["progress"] = int(done * 100 / total)
                part.replace(work / name)
        self._set(state="verifying", progress=100)
        verify_bundle(work, bundle, Path(self.cfg["public_key"]).read_bytes())
        dest = Path(self.cfg["releases_dir"]) / ver
        staging = dest.with_name(ver + ".staging")
        shutil.rmtree(staging, ignore_errors=True)
        staging.mkdir(parents=True)
        safe_extract(work / bundle, staging)
        if (staging / "VERSION").read_text().strip() != ver:
            raise ValueError("bundle VERSION does not match release tag")
        shutil.rmtree(dest, ignore_errors=True)
        staging.rename(dest)
        self._set(state="ready", available=ver)
        return dest

    def apply(self, ver: str) -> None:
        if not (Path(self.cfg["releases_dir"]) / ver / "VERSION").exists():
            raise ValueError(f"release {ver} is not staged")
        unit = self.cfg["apply_unit"].format(version=ver)
        self._set(state="installing")
        # violoopd itself gets restarted by the unit, so hand off and don't wait.
        subprocess.run(["sudo", "-n", "systemctl", "start", "--no-block", unit], check=True, timeout=15)

    async def run_once(self, auto_apply: bool = False) -> None:
        try:
            rel = await self.check()
            if rel and self.cfg.get("auto_download", True):
                await self.download_and_stage(rel)
                if auto_apply:
                    self.apply(rel["version"])
        except Exception as e:  # noqa: BLE001 - never crash the daemon on update problems
            log.warning("update failed: %s", e)
            self._set(state="error", error=str(e))

    async def loop(self) -> None:
        await asyncio.sleep(60)  # let the device settle after boot
        while True:
            await self.run_once()
            await asyncio.sleep(float(self.cfg["check_interval_h"]) * 3600)


def cli() -> None:
    from .config import load_config

    ap = argparse.ArgumentParser(prog="violoop-update")
    sub = ap.add_subparsers(dest="cmd", required=True)
    sub.add_parser("check")
    sub.add_parser("install", help="check, download, verify and apply the newest release")
    v = sub.add_parser("verify", help="verify a downloaded release directory")
    v.add_argument("dir")
    v.add_argument("version")
    args = ap.parse_args()
    cfg = load_config()
    up = Updater(cfg["update"], cfg.data_dir)
    if args.cmd == "check":
        rel = asyncio.run(up.check())
        print(json.dumps(up.state, indent=2))
        raise SystemExit(0 if rel is None else 10)
    if args.cmd == "install":
        asyncio.run(up.run_once(auto_apply=True))
        print(json.dumps(up.state, indent=2))
    if args.cmd == "verify":
        verify_bundle(Path(args.dir), f"violoop-device-{args.version}.tar.gz",
                      Path(cfg["update"]["public_key"]).read_bytes())
        print("OK")


if __name__ == "__main__":
    cli()
