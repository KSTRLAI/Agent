"""systemd integration: READY=1 and WATCHDOG=1 heartbeats (Type=notify, WatchdogSec=30).

The heartbeat is only sent while the event loop is responsive *and* the capture
thread is alive, so a wedged daemon is restarted by systemd instead of hanging.
"""
from __future__ import annotations

import asyncio
import os
import socket


def sd_notify(msg: str) -> bool:
    addr = os.environ.get("NOTIFY_SOCKET")
    if not addr:
        return False
    if addr.startswith("@"):
        addr = "\0" + addr[1:]
    with socket.socket(socket.AF_UNIX, socket.SOCK_DGRAM) as s:
        try:
            s.connect(addr)
            s.sendall(msg.encode())
            return True
        except OSError:
            return False


async def watchdog_loop(svc) -> None:
    sd_notify("READY=1")
    usec = int(os.environ.get("WATCHDOG_USEC", "0"))
    interval = usec / 2e6 if usec else 10.0
    while True:
        th = svc.capture._thread
        if th is None or th.is_alive():
            sd_notify("WATCHDOG=1")
            sd_notify(f"STATUS=model={svc.backend.name} screen={'on' if svc.capture.signal else 'no signal'}")
        await asyncio.sleep(interval)
