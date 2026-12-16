"""Action plans: parsed from model output, shown for approval, executed over HID.

Nothing touches the PC until a human presses APPROVE (device screen, notch, or
API). STOP cancels a pending plan or aborts a running one between steps and
releases all keys/buttons.

Model output format (inside the reply, optionally in a ```json fence):
{"plan": {"title": "...", "steps": [
   {"action": "click", "x": 512, "y": 300, "label": "Open Chrome"},
   {"action": "type", "text": "hello"},
   {"action": "key", "keys": "ctrl+s"}
]}}
x/y are on a 0..1000 grid over the screenshot (resolution independent).
"""
from __future__ import annotations

import json
import re
import threading
import time
import uuid
from dataclasses import asdict, dataclass, field
from typing import Any

from .events import EventBus
from .hid import HidOutput, parse_combo

ACTIONS = {"click", "double_click", "right_click", "move", "drag", "scroll", "type", "key", "wait"}
GRID = 1000.0
MAX_STEPS = 25


class PlanError(ValueError):
    pass


@dataclass
class Step:
    action: str
    label: str = ""
    x: float | None = None
    y: float | None = None
    x2: float | None = None
    y2: float | None = None
    text: str | None = None
    keys: str | None = None
    amount: int | None = None
    seconds: float | None = None
    status: str = "pending"  # pending | running | done | failed | skipped
    error: str | None = None

    def describe(self) -> str:
        if self.label:
            return self.label
        a = self.action
        if a in ("click", "double_click", "right_click", "move"):
            return f"{a.replace('_', ' ').title()} at ({self.x:.0f}, {self.y:.0f})"
        if a == "drag":
            return f"Drag ({self.x:.0f},{self.y:.0f}) → ({self.x2:.0f},{self.y2:.0f})"
        if a == "type":
            t = self.text or ""
            return f'Type "{t[:40]}{"…" if len(t) > 40 else ""}"'
        if a == "key":
            return f"Press {self.keys}"
        if a == "scroll":
            return f"Scroll {'up' if (self.amount or 0) > 0 else 'down'} {abs(self.amount or 0)}"
        return f"Wait {self.seconds or 1:.1f}s"


@dataclass
class Plan:
    title: str
    steps: list[Step]
    id: str = field(default_factory=lambda: uuid.uuid4().hex[:12])
    conversation_id: str | None = None
    status: str = "pending"  # pending | running | done | stopped | failed | rejected
    created: float = field(default_factory=time.time)
    current: int = -1

    def to_dict(self) -> dict[str, Any]:
        d = asdict(self)
        for s, sd in zip(self.steps, d["steps"]):
            sd["description"] = s.describe()
        return d


def _num(v: Any, name: str) -> float:
    try:
        f = float(v)
    except (TypeError, ValueError):
        raise PlanError(f"{name} must be a number") from None
    if not 0 <= f <= GRID:
        raise PlanError(f"{name}={f} outside 0..{GRID:.0f}")
    return f


def validate_step(raw: dict[str, Any]) -> Step:
    if not isinstance(raw, dict):
        raise PlanError("step must be an object")
    a = str(raw.get("action", "")).lower().strip()
    if a not in ACTIONS:
        raise PlanError(f"unknown action '{a}'")
    st = Step(action=a, label=str(raw.get("label", ""))[:120])
    if a in ("click", "double_click", "right_click", "move", "drag"):
        st.x, st.y = _num(raw.get("x"), "x"), _num(raw.get("y"), "y")
    if a == "drag":
        st.x2, st.y2 = _num(raw.get("x2"), "x2"), _num(raw.get("y2"), "y2")
    if a == "type":
        st.text = str(raw.get("text", ""))
        if not st.text or len(st.text) > 2000:
            raise PlanError("type needs 1..2000 chars of text")
    if a == "key":
        st.keys = str(raw.get("keys", ""))
        parse_combo(st.keys)  # raises ValueError on bad key names
    if a == "scroll":
        st.amount = int(raw.get("amount", -3))
        if not -50 <= st.amount <= 50:
            raise PlanError("scroll amount must be -50..50")
    if a == "wait":
        st.seconds = float(raw.get("seconds", 1.0))
        if not 0 < st.seconds <= 10:
            raise PlanError("wait must be 0..10 s")
    return st


_JSON_FENCE = re.compile(r"```(?:json)?\s*(\{.*?\})\s*```", re.S)


def _candidate_json(text: str) -> list[str]:
    out = [m.group(1) for m in _JSON_FENCE.finditer(text)]
    # also try the outermost {...} span (models often skip the fence)
    i, j = text.find("{"), text.rfind("}")
    if i != -1 and j > i:
        out.append(text[i : j + 1])
    return out


def parse_plan(text: str) -> Plan | None:
    """Extract a plan from model output. Returns None if the reply holds no plan."""
    for cand in _candidate_json(text):
        try:
            obj = json.loads(cand)
        except json.JSONDecodeError:
            continue
        if not isinstance(obj, dict):
            continue
        p = obj.get("plan", obj if "steps" in obj else None)
        if not isinstance(p, dict) or not isinstance(p.get("steps"), list):
            continue
        steps_raw = p["steps"]
        if not steps_raw:
            return None
        if len(steps_raw) > MAX_STEPS:
            raise PlanError(f"plan has {len(steps_raw)} steps; max is {MAX_STEPS}")
        try:
            steps = [validate_step(s) for s in steps_raw]
        except ValueError as e:
            raise PlanError(str(e)) from e
        return Plan(title=str(p.get("title", "Proposed actions"))[:120], steps=steps)
    return None


def strip_plan_json(text: str) -> str:
    """Reply text minus the JSON block, for showing in chat bubbles."""
    t = _JSON_FENCE.sub("", text)
    i, j = t.find('{"plan"'), t.rfind("}")
    if i != -1 and j > i:
        t = t[:i] + t[j + 1 :]
    return t.strip()


class PlanExecutor:
    """Holds the single current plan; runs it in a worker thread after approval."""

    def __init__(self, hid: HidOutput, bus: EventBus, step_delay_ms: int = 350) -> None:
        self.hid = hid
        self.bus = bus
        self.step_delay = step_delay_ms / 1000
        self.plan: Plan | None = None
        self.history: list[Plan] = []
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None
        self._lock = threading.Lock()

    def propose(self, plan: Plan) -> Plan:
        with self._lock:
            if self.plan and self.plan.status == "running":
                raise PlanError("another plan is running; stop it first")
            if self.plan and self.plan.status == "pending":
                self.plan.status = "rejected"
                self.history.append(self.plan)
            self.plan = plan
        self.bus.publish("plan.proposed", plan=plan.to_dict())
        return plan

    def approve(self, plan_id: str) -> Plan:
        with self._lock:
            p = self.plan
            if not p or p.id != plan_id:
                raise PlanError("no such pending plan")
            if p.status != "pending":
                raise PlanError(f"plan is {p.status}")
            p.status = "running"
            self._stop.clear()
            self._thread = threading.Thread(target=self._run, args=(p,), daemon=True, name="plan")
            self._thread.start()
        self.bus.publish("plan.running", plan=p.to_dict())
        return p

    def stop(self) -> Plan | None:
        with self._lock:
            p = self.plan
            if not p:
                return None
            if p.status == "pending":
                p.status = "rejected"
            elif p.status == "running":
                self._stop.set()
        self.hid.release_all()
        if self._thread and p.status == "running":
            self._thread.join(timeout=5)
        self.bus.publish("plan.stopped", plan=p.to_dict())
        return p

    def wait(self, timeout: float = 30) -> None:
        if self._thread:
            self._thread.join(timeout)

    # ---- worker ----------------------------------------------------------
    def _run(self, p: Plan) -> None:
        try:
            for i, st in enumerate(p.steps):
                if self._stop.is_set():
                    st.status = "skipped"
                    continue
                p.current = i
                st.status = "running"
                self.bus.publish_threadsafe("plan.step", plan_id=p.id, index=i, status="running")
                try:
                    self._exec(st)
                    st.status = "done"
                except Exception as e:  # noqa: BLE001 - surface any HID error to the UI
                    st.status, st.error = "failed", str(e)
                    self.bus.publish_threadsafe("plan.step", plan_id=p.id, index=i, status="failed", error=str(e))
                    p.status = "failed"
                    break
                self.bus.publish_threadsafe("plan.step", plan_id=p.id, index=i, status="done")
                self._stop.wait(self.step_delay)
            if p.status == "running":
                p.status = "stopped" if self._stop.is_set() else "done"
            for st in p.steps:
                if st.status == "pending":
                    st.status = "skipped"
        finally:
            self.hid.release_all()
            self.history.append(p)
            self.history = self.history[-20:]
            self.bus.publish_threadsafe("plan.finished", plan=p.to_dict())

    def _exec(self, st: Step) -> None:
        g = GRID
        a = st.action
        if a in ("click", "double_click", "right_click", "move", "drag"):
            self.hid.move_norm(st.x / g, st.y / g)
            time.sleep(0.05)
        if a == "click":
            self.hid.click("left")
        elif a == "double_click":
            self.hid.click("left", 2)
        elif a == "right_click":
            self.hid.click("right")
        elif a == "drag":
            self.hid.drag_norm(st.x / g, st.y / g, st.x2 / g, st.y2 / g)
        elif a == "type":
            skipped = self.hid.type_text(st.text or "")
            if skipped:
                st.error = f"skipped untypeable characters: {''.join(sorted(set(skipped)))[:20]}"
        elif a == "key":
            self.hid.key_combo(st.keys or "")
        elif a == "scroll":
            self.hid.scroll(st.amount or 0)
        elif a == "wait":
            self._stop.wait(st.seconds or 1.0)
