import asyncio

from violoop.config import DEFAULTS
from violoop.context import ContextManager, HistoryStore
from violoop.context.store import fts_query
from violoop.llm.mock import MockBackend


def make(tmp_path, window_tokens=400):
    cfg = dict(DEFAULTS["context"], window_tokens=window_tokens, recall_max_chars=600)
    store = HistoryStore(tmp_path / "h.db")
    backend = MockBackend(delay=0)
    return ContextManager(cfg, DEFAULTS["model"], store, backend, tmp_path), store, backend


def test_fts_query_is_safe():
    assert fts_query('DROP "table"; NEAR( foo* ) the and') == '"drop" OR "table" OR "near" OR "foo"'
    assert fts_query("a an") == ""


def test_history_persists_and_is_searchable(tmp_path):
    store = HistoryStore(tmp_path / "h.db")
    cid = store.create_conversation("Taxes")
    store.add_message(cid, "user", "Where is my 2025 tax receipt PDF?")
    store.add_message(cid, "assistant", "It is in Documents/Finance.")
    store2 = HistoryStore(tmp_path / "h.db")  # reopen: survives restarts
    hits = store2.search("tax receipt")
    assert hits and hits[0]["title"] == "Taxes"


def test_eviction_keeps_window_in_budget_and_digest(tmp_path):
    ctx, store, _ = make(tmp_path, window_tokens=600)
    cid = store.create_conversation("Long")
    for i in range(30):
        ctx.record(cid, "user", f"question {i} about the quarterly budget spreadsheet " * 3)
        ctx.record(cid, "assistant", f"answer {i} with some detail " * 3)
    msgs, _ = ctx.build(cid, "and now?", None, act=False)
    window = ctx.window(cid)
    assert sum(m["tokens"] for m in window) <= 600
    assert window[0]["role"] == "user"
    conv = store.conversation(cid)
    assert "question 0" in conv["summary"] or "question 1" in conv["summary"] or conv["summary"]
    assert "Earlier in this conversation" in msgs[0]["content"]
    assert store.stats()["messages"] == 60  # nothing lost from disk
    assert store.stats()["in_window"] == len(window)


def test_recall_pulls_other_conversations(tmp_path):
    ctx, store, _ = make(tmp_path)
    old = store.create_conversation("Wi-Fi setup")
    ctx.record(old, "user", "The router admin password is on the sticker under the Netgear router")
    new = store.create_conversation("Today")
    msgs, hits = ctx.build(new, "where was the netgear router password again?", None, act=False)
    assert hits and hits[0]["conv_id"] == old
    assert msgs[-1]["content"].startswith("Relevant earlier context")
    assert msgs[-1]["content"].endswith("where was the netgear router password again?")


def test_kv_offload_and_restore_on_switch(tmp_path):
    ctx, store, backend = make(tmp_path)
    a = store.create_conversation("A")
    b = store.create_conversation("B")

    async def flow():
        await ctx.activate(a)
        backend.live_tokens = 123
        ctx.active_dirty = True
        await ctx.activate(b)  # A's KV goes to disk
        assert store.conversation(a)["kv_saved"] == 1
        assert backend.live_tokens == 0
        await ctx.activate(a)  # and comes back
        assert backend.live_tokens == 123
        assert ctx.restores == 1 and ctx.offloads == 1

    asyncio.run(flow())


def test_stable_prefix_between_turns(tmp_path):
    """System + window must be a prefix of the next turn's prompt (KV reuse)."""
    ctx, store, _ = make(tmp_path, window_tokens=4000)
    cid = store.create_conversation("P")
    m1, _ = ctx.build(cid, "hello there", None, act=False)
    ctx.record(cid, "user", "hello there")
    ctx.record(cid, "assistant", "hi!")
    m2, _ = ctx.build(cid, "next question", None, act=False)
    assert m2[0] == m1[0]
    assert m2[1]["content"] == "hello there"
