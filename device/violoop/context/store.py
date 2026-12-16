"""Persistent, searchable chat history on the NVMe (SQLite + FTS5).

Every message is stored here the moment it is created; RAM only holds the hot
window. Messages evicted from the window are flagged `in_window=0` and stay
searchable for recall.
"""
from __future__ import annotations

import re
import sqlite3
import threading
import time
import uuid
from pathlib import Path

SCHEMA = """
PRAGMA journal_mode=WAL;
PRAGMA synchronous=NORMAL;
CREATE TABLE IF NOT EXISTS conversations (
  id TEXT PRIMARY KEY, title TEXT NOT NULL, created REAL NOT NULL, updated REAL NOT NULL,
  summary TEXT NOT NULL DEFAULT '', kv_saved INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  conv_id TEXT NOT NULL REFERENCES conversations(id) ON DELETE CASCADE,
  role TEXT NOT NULL, content TEXT NOT NULL, image_path TEXT,
  tokens INTEGER NOT NULL, created REAL NOT NULL, in_window INTEGER NOT NULL DEFAULT 1
);
CREATE INDEX IF NOT EXISTS messages_conv ON messages(conv_id, id);
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(
  content, content='messages', content_rowid='id', tokenize='porter unicode61'
);
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
  INSERT INTO messages_fts(rowid, content) VALUES (new.id, new.content);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
  INSERT INTO messages_fts(messages_fts, rowid, content) VALUES ('delete', old.id, old.content);
END;
"""

_WORD = re.compile(r"[A-Za-z0-9]{3,}")
STOP = set("the and for are but not you your with this that have from what can how please could would "
           "about there their them then than into just like make show tell does doing done".split())


def estimate_tokens(text: str) -> int:
    # ~3.6 chars/token for English with Gemma/Qwen tokenizers; conservative.
    return max(1, int(len(text) / 3.6) + 4)


def fts_query(text: str, max_terms: int = 12) -> str:
    """Turn free text into a safe FTS5 OR-query (no syntax injection)."""
    seen: list[str] = []
    for w in _WORD.findall(text.lower()):
        if w not in STOP and w not in seen:
            seen.append(w)
    return " OR ".join(f'"{w}"' for w in seen[:max_terms])


class HistoryStore:
    def __init__(self, path: Path) -> None:
        path.parent.mkdir(parents=True, exist_ok=True)
        self.path = path
        self._lock = threading.Lock()
        self.db = sqlite3.connect(str(path), check_same_thread=False)
        self.db.row_factory = sqlite3.Row
        self.db.execute("PRAGMA foreign_keys=ON")
        self.db.executescript(SCHEMA)

    # ---- conversations ---------------------------------------------------
    def create_conversation(self, title: str = "New chat", conv_id: str | None = None) -> str:
        cid = conv_id or uuid.uuid4().hex[:16]
        now = time.time()
        with self._lock, self.db:
            self.db.execute("INSERT OR IGNORE INTO conversations(id,title,created,updated) VALUES (?,?,?,?)",
                            (cid, title, now, now))
        return cid

    def conversation(self, cid: str) -> dict | None:
        r = self.db.execute("SELECT * FROM conversations WHERE id=?", (cid,)).fetchone()
        return dict(r) if r else None

    def list_conversations(self, limit: int = 50) -> list[dict]:
        rows = self.db.execute(
            "SELECT c.*, (SELECT COUNT(*) FROM messages m WHERE m.conv_id=c.id) AS n "
            "FROM conversations c ORDER BY updated DESC LIMIT ?", (limit,)).fetchall()
        return [dict(r) for r in rows]

    def set_title(self, cid: str, title: str) -> None:
        with self._lock, self.db:
            self.db.execute("UPDATE conversations SET title=? WHERE id=?", (title[:80], cid))

    def set_summary(self, cid: str, summary: str) -> None:
        with self._lock, self.db:
            self.db.execute("UPDATE conversations SET summary=? WHERE id=?", (summary, cid))

    def set_kv_saved(self, cid: str, saved: bool) -> None:
        with self._lock, self.db:
            self.db.execute("UPDATE conversations SET kv_saved=? WHERE id=?", (int(saved), cid))

    def delete_conversation(self, cid: str) -> None:
        with self._lock, self.db:
            self.db.execute("DELETE FROM messages WHERE conv_id=?", (cid,))
            self.db.execute("DELETE FROM conversations WHERE id=?", (cid,))

    # ---- messages --------------------------------------------------------
    def add_message(self, cid: str, role: str, content: str, image_path: str | None = None,
                    tokens: int | None = None) -> int:
        now = time.time()
        with self._lock, self.db:
            cur = self.db.execute(
                "INSERT INTO messages(conv_id,role,content,image_path,tokens,created) VALUES (?,?,?,?,?,?)",
                (cid, role, content, image_path, tokens or estimate_tokens(content), now))
            self.db.execute("UPDATE conversations SET updated=? WHERE id=?", (now, cid))
            return int(cur.lastrowid)

    def messages(self, cid: str, only_window: bool = False, limit: int = 500) -> list[dict]:
        q = "SELECT * FROM messages WHERE conv_id=?" + (" AND in_window=1" if only_window else "")
        rows = self.db.execute(q + " ORDER BY id DESC LIMIT ?", (cid, limit)).fetchall()
        return [dict(r) for r in reversed(rows)]

    def evict(self, ids: list[int]) -> None:
        if not ids:
            return
        with self._lock, self.db:
            self.db.executemany("UPDATE messages SET in_window=0 WHERE id=?", [(i,) for i in ids])

    def search(self, text: str, limit: int = 5, exclude_conv: str | None = None,
               exclude_ids: set[int] | None = None) -> list[dict]:
        q = fts_query(text)
        if not q:
            return []
        rows = self.db.execute(
            "SELECT m.id, m.conv_id, m.role, m.content, m.created, m.in_window, c.title, bm25(messages_fts) AS score "
            "FROM messages_fts JOIN messages m ON m.id = messages_fts.rowid "
            "JOIN conversations c ON c.id = m.conv_id "
            "WHERE messages_fts MATCH ? ORDER BY score LIMIT ?", (q, limit * 4)).fetchall()
        out = []
        for r in rows:
            d = dict(r)
            if exclude_ids and d["id"] in exclude_ids:
                continue
            if exclude_conv and d["conv_id"] == exclude_conv and d["in_window"]:
                continue  # already in the hot window
            out.append(d)
            if len(out) >= limit:
                break
        return out

    def stats(self) -> dict:
        r = self.db.execute(
            "SELECT (SELECT COUNT(*) FROM conversations) AS conversations, COUNT(*) AS messages, "
            "COALESCE(SUM(in_window),0) AS in_window, COALESCE(SUM(tokens),0) AS tokens FROM messages").fetchone()
        d = dict(r)
        try:
            d["db_bytes"] = self.path.stat().st_size + sum(
                p.stat().st_size for p in self.path.parent.glob(self.path.name + "-*") if p.exists())
        except OSError:
            d["db_bytes"] = 0
        return d
