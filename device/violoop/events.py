"""Tiny in-process pub/sub used to push state to every UI over /ws/events."""
from __future__ import annotations

import asyncio
import time
from typing import Any


class EventBus:
    def __init__(self, queue_size: int = 256) -> None:
        self._subs: set[asyncio.Queue] = set()
        self._queue_size = queue_size
        self._loop: asyncio.AbstractEventLoop | None = None

    def bind_loop(self, loop: asyncio.AbstractEventLoop) -> None:
        self._loop = loop

    def subscribe(self) -> asyncio.Queue:
        q: asyncio.Queue = asyncio.Queue(self._queue_size)
        self._subs.add(q)
        return q

    def unsubscribe(self, q: asyncio.Queue) -> None:
        self._subs.discard(q)

    def publish(self, type_: str, **data: Any) -> None:
        """Publish from the event loop thread."""
        evt = {"type": type_, "ts": time.time(), **data}
        for q in list(self._subs):
            if q.full():  # slow client: drop its oldest event rather than block everyone
                try:
                    q.get_nowait()
                except asyncio.QueueEmpty:
                    pass
            q.put_nowait(evt)

    def publish_threadsafe(self, type_: str, **data: Any) -> None:
        """Publish from a worker thread (capture loop, HID executor)."""
        if self._loop is None:
            return
        self._loop.call_soon_threadsafe(lambda: self.publish(type_, **data))

    @property
    def subscriber_count(self) -> int:
        return len(self._subs)
