"""Entry point: `violoopd` (or `python -m violoop.main`)."""
from __future__ import annotations

import logging
import os

import uvicorn

from .api import create_app
from .config import load_config


def run() -> None:
    logging.basicConfig(level=os.environ.get("VIOLOOP_LOG", "INFO"),
                        format="%(asctime)s %(levelname)s %(name)s: %(message)s")
    cfg = load_config()
    app = create_app(cfg)
    uvicorn.run(app, host=cfg["server"]["host"], port=int(cfg["server"]["port"]), log_level="info",
                ws_ping_interval=20, ws_ping_timeout=20)


if __name__ == "__main__":
    run()
