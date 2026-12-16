#!/bin/bash
# Prepare this unpacked release in place (no network needed): Python venv from the
# bundled aarch64 wheels. Run by customize-image.sh (image build) and by
# violoop-update-apply (updates) BEFORE the release becomes /opt/violoop/current.
set -euo pipefail
REL="$(cd "$(dirname "$0")" && pwd)"
cd "$REL"
python3 -m venv --clear "$REL/venv"
if [ -d "$REL/wheels" ] && ls "$REL"/wheels/*.whl >/dev/null 2>&1; then
  "$REL/venv/bin/pip" install --no-index --find-links "$REL/wheels" -r "$REL/requirements.txt"
else
  echo "no bundled wheels; installing from PyPI" >&2
  "$REL/venv/bin/pip" install -r "$REL/requirements.txt"
fi
# smoke test: the package must import with this venv
PYTHONPATH="$REL/src" "$REL/venv/bin/python" -c "import violoop.api, violoop; print('violoop', violoop.__version__)"
chmod +x "$REL/native-build.sh" 2>/dev/null || true
if [ "$(id -u)" = 0 ] && id violoop >/dev/null 2>&1; then chown -R violoop:violoop "$REL"; fi
