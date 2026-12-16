import numpy as np
import pytest

from violoop.actions import PlanError, parse_plan, strip_plan_json
from violoop.changedetect import ChangeDetector, thumbnail
from violoop.hid import HidOutput, char_to_report, keyboard_report, mouse_report, parse_combo


# ---------------------------------------------------------------- change detection
def frame(v, box=None):
    f = np.full((720, 1280, 3), v, np.uint8)
    if box:
        x0, y0, x1, y1 = box
        f[y0:y1, x0:x1] = 255 - v
    return f


def test_thumbnail_shape_and_value():
    t = thumbnail(frame(100))
    assert t.shape == (36, 64)
    assert abs(float(t.mean()) - 100) < 0.5


def test_change_detector_reports_once_after_stable():
    d = ChangeDetector(stable_frames=2)
    assert d.feed(frame(30)) is True  # first frame
    assert d.feed(frame(30)) is False  # identical
    changed = frame(30, (100, 100, 900, 600))
    results = [d.feed(changed) for _ in range(4)]
    assert results.count(True) == 1
    assert d.feed(changed) is False


def test_change_detector_ignores_caret_blink():
    d = ChangeDetector()
    d.feed(frame(30))
    tiny = frame(30, (500, 300, 502, 320))  # a blinking text cursor
    assert not any(d.feed(tiny if i % 2 else frame(30)) for i in range(10))


# ---------------------------------------------------------------- HID
def test_keyboard_reports():
    assert keyboard_report(0) == bytes(8)
    assert char_to_report("a") == (0, 0x04)
    assert char_to_report("A") == (0x02, 0x04)
    assert char_to_report("!") == (0x02, 0x1E)
    assert char_to_report("é") is None
    assert parse_combo("ctrl+shift+esc") == (0x03, [0x29])
    with pytest.raises(ValueError):
        parse_combo("ctrl+nope")


def test_mouse_report_clamps():
    r = mouse_report(1, 40000, -5, 300)
    assert len(r) == 6 and r[0] == 1
    assert int.from_bytes(r[1:3], "little") == 32767
    assert int.from_bytes(r[3:5], "little") == 0
    assert r[5] == 127


def test_type_text_mock_releases_every_key():
    h = HidOutput({"backend": "mock", "keyboard": "", "mouse": "", "type_delay_ms": 0})
    skipped = h.type_text("Hi!ü")
    assert skipped == ["ü"]
    kbd = [r for w, r in h.log if w == "kbd"]
    assert len(kbd) == 6  # 3 chars x (press + release)
    assert kbd[1] == bytes(8) and kbd[-1] == bytes(8)


# ---------------------------------------------------------------- plans
def test_parse_plan_from_fenced_json():
    text = 'Sure.\n```json\n{"plan": {"title": "Save", "steps": [{"action": "key", "keys": "ctrl+s"}, {"action": "click", "x": 500, "y": 250}]}}\n```'
    p = parse_plan(text)
    assert p and p.title == "Save" and len(p.steps) == 2
    assert p.steps[1].describe().startswith("Click at (500")
    assert strip_plan_json(text) == "Sure."


def test_parse_plan_rejects_bad_steps():
    with pytest.raises(PlanError):
        parse_plan('{"plan": {"steps": [{"action": "click", "x": 5000, "y": 1}]}}')
    with pytest.raises(PlanError):
        parse_plan('{"plan": {"steps": [{"action": "rm -rf"}]}}')
    assert parse_plan("no plan here") is None
