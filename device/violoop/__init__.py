"""Violoop device runtime."""
from pathlib import Path

def _read_version() -> str:
    # A release bundle carries a VERSION file next to the package; dev checkouts fall back.
    here = Path(__file__).resolve().parent
    for p in (here.parent / "VERSION", here.parent.parent / "VERSION", Path("/opt/violoop/current/VERSION")):
        try:
            return p.read_text().strip()
        except OSError:
            continue
    return "0.0.0-dev"

__version__ = _read_version()
