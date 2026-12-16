import hashlib
import io
import tarfile

import pytest
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec

from violoop.updater import is_newer, parse_sums, safe_extract, verify_bundle


def keypair():
    k = ec.generate_private_key(ec.SECP256R1())
    pub = k.public_key().public_bytes(serialization.Encoding.PEM, serialization.PublicFormat.SubjectPublicKeyInfo)
    return k, pub


def make_release(d, ver, key, tamper=False):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        data = ver.encode()
        ti = tarfile.TarInfo("VERSION")
        ti.size = len(data)
        tf.addfile(ti, io.BytesIO(data))
    name = f"violoop-device-{ver}.tar.gz"
    (d / name).write_bytes(buf.getvalue())
    sums = f"{hashlib.sha256(buf.getvalue()).hexdigest()}  {name}\n".encode()
    (d / "SHA256SUMS").write_bytes(sums)
    (d / "SHA256SUMS.sig").write_bytes(key.sign(sums, ec.ECDSA(hashes.SHA256())))
    if tamper:
        (d / name).write_bytes(buf.getvalue() + b"x")
    return name


def test_versions():
    assert is_newer("1.2.0", "1.1.9")
    assert is_newer("1.2.0", "1.2.0-rc1")
    assert not is_newer("1.2.0-rc1", "1.2.0")
    assert not is_newer("garbage", "0.0.1")
    assert parse_sums("ab" * 32 + "  file.tgz\n")["file.tgz"] == "ab" * 32


def test_verify_ok_and_tampered(tmp_path):
    key, pub = keypair()
    name = make_release(tmp_path, "1.0.0", key)
    verify_bundle(tmp_path, name, pub)
    make_release(tmp_path, "1.0.0", key, tamper=True)
    with pytest.raises(ValueError, match="checksum"):
        verify_bundle(tmp_path, name, pub)


def test_verify_wrong_key(tmp_path):
    key, _ = keypair()
    _, other_pub = keypair()
    name = make_release(tmp_path, "1.0.0", key)
    with pytest.raises(ValueError, match="signature"):
        verify_bundle(tmp_path, name, other_pub)


def test_safe_extract_blocks_traversal(tmp_path):
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tf:
        ti = tarfile.TarInfo("../evil")
        ti.size = 1
        tf.addfile(ti, io.BytesIO(b"x"))
    p = tmp_path / "b.tgz"
    p.write_bytes(buf.getvalue())
    (tmp_path / "out").mkdir()
    with pytest.raises(ValueError):
        safe_extract(p, tmp_path / "out")
