"""Unit and API tests for ScreenWall state-service."""

from __future__ import annotations

import io
import tempfile
import unittest
from pathlib import Path

from PIL import Image, ImageDraw

from app import ServiceRuntime, create_app
from client import SnapFrame
from engine import StateEngine, inspect_roi


def make_jpeg(color: tuple[int, int, int], size: tuple[int, int] = (320, 180), rect: tuple[tuple[int, int, int, int], tuple[int, int, int]] | None = None) -> bytes:
    img = Image.new("RGB", size, color)
    if rect is not None:
        box, rcol = rect
        draw = ImageDraw.Draw(img)
        draw.rectangle(box, fill=rcol)
    buf = io.BytesIO()
    img.save(buf, format="JPEG", quality=92)
    return buf.getvalue()


class EngineTests(unittest.TestCase):
    def setUp(self) -> None:
        self.tmp = tempfile.TemporaryDirectory()
        self.data_dir = Path(self.tmp.name)
        self.engine = StateEngine(self.data_dir)

    def tearDown(self) -> None:
        self.tmp.cleanup()

    def test_desktop_and_window_rules(self) -> None:
        self.engine.save_rules(
            {
                "default_state": {"label": "正常", "tone": "good"},
                "rules": [
                    {
                        "id": "lock",
                        "name": "锁屏",
                        "enabled": True,
                        "label": "锁屏",
                        "tone": "muted",
                        "confirm": 1,
                        "match": "all",
                        "conditions": [{"type": "desktop", "desktop": "Winlogon"}],
                    },
                    {
                        "id": "errwin",
                        "name": "报错弹窗",
                        "enabled": True,
                        "label": "异常",
                        "tone": "bad",
                        "confirm": 1,
                        "match": "all",
                        "conditions": [{"type": "desktop", "window_contains": "错误"}],
                    },
                ],
            }
        )
        raw = make_jpeg((50, 80, 120))
        f_lock = SnapFrame("pc1", raw, 320, 180, "Winlogon", "", 100.0)
        res = self.engine.evaluate(f_lock)
        self.assertEqual(res.state["label"], "锁屏")

        f_err = SnapFrame("pc1", raw, 320, 180, "Default", "程序发生错误 - 提示", 103.0)
        res = self.engine.evaluate(f_err)
        self.assertEqual(res.state["label"], "异常")

        f_ok = SnapFrame("pc1", raw, 320, 180, "Default", "游戏主界面", 106.0)
        res = self.engine.evaluate(f_ok)
        self.assertEqual(res.state["label"], "正常")

    def test_black_screen_with_debounce(self) -> None:
        black = make_jpeg((2, 2, 2))
        bright = make_jpeg((200, 200, 200))
        # First establish normal state.
        r0 = self.engine.evaluate(SnapFrame("pc1", bright, 320, 180, "Default", "", 10.0))
        self.assertEqual(r0.state["label"], "正常")
        # Default black rule has confirm=2: first black frame keeps committed state.
        r1 = self.engine.evaluate(SnapFrame("pc1", black, 320, 180, "Default", "", 13.0))
        self.assertEqual(r1.state["label"], "正常")
        # Second consecutive black frame switches to 黑屏.
        r2 = self.engine.evaluate(SnapFrame("pc1", black, 320, 180, "Default", "", 16.0))
        self.assertEqual(r2.state["label"], "黑屏")
        self.assertEqual(r2.state["tone"], "bad")

    def test_roi_color_and_template(self) -> None:
        raw = make_jpeg((20, 30, 40), rect=((32, 18, 128, 72), (16, 185, 129)))
        img = Image.open(io.BytesIO(raw))
        roi = [0.1, 0.1, 0.4, 0.4]
        info = inspect_roi(img, roi)
        self.assertTrue(info["hex"].startswith("#"))
        # Save exact ROI crop as template.
        img.crop((32, 18, 128, 72)).save(self.engine.templates_dir / "green_box.png")

        self.engine.save_rules(
            {
                "default_state": {"label": "空闲", "tone": "muted"},
                "rules": [
                    {
                        "id": "both",
                        "name": "绿框特征",
                        "enabled": True,
                        "label": "运行中",
                        "tone": "good",
                        "confirm": 1,
                        "match": "all",
                        "conditions": [
                            {"type": "roi_color", "roi": roi, "color": "#10b981", "tolerance": 25, "min_ratio": 0.8},
                            {"type": "roi_template", "roi": roi, "template": "green_box.png", "min_similarity": 0.9},
                        ],
                    }
                ],
            }
        )
        res = self.engine.evaluate(SnapFrame("pc1", raw, 320, 180, "Default", "", 10.0))
        self.assertEqual(res.state["label"], "运行中")

        other = make_jpeg((20, 30, 40), rect=((32, 18, 128, 72), (220, 38, 38)))
        res2 = self.engine.evaluate(SnapFrame("pc1", other, 320, 180, "Default", "", 13.0))
        self.assertEqual(res2.state["label"], "空闲")

    def test_static_screen(self) -> None:
        self.engine.save_rules(
            {
                "default_state": {"label": "活动", "tone": "good"},
                "rules": [
                    {
                        "id": "st",
                        "name": "静止",
                        "enabled": True,
                        "label": "卡死",
                        "tone": "warn",
                        "confirm": 1,
                        "match": "all",
                        "conditions": [{"type": "static_screen", "diff_threshold": 2.0, "min_seconds": 10}],
                    }
                ],
            }
        )
        frame1 = make_jpeg((100, 120, 140))
        r1 = self.engine.evaluate(SnapFrame("pc1", frame1, 320, 180, "Default", "", 100.0))
        self.assertEqual(r1.state["label"], "活动")
        r2 = self.engine.evaluate(SnapFrame("pc1", frame1, 320, 180, "Default", "", 105.0))
        self.assertEqual(r2.state["label"], "活动")
        r3 = self.engine.evaluate(SnapFrame("pc1", frame1, 320, 180, "Default", "", 112.0))
        self.assertEqual(r3.state["label"], "卡死")

    def test_flask_api_and_roi_inspect(self) -> None:
        rt = ServiceRuntime(self.data_dir)
        raw = make_jpeg((10, 20, 30), rect=((32, 18, 160, 90), (59, 130, 246)))
        rt.frames["pc1"] = SnapFrame("pc1", raw, 320, 180, "Default", "测试窗口", 50.0)
        rt.agents = [{"id": "pc1", "name": "PC-1", "online": True}]

        app = create_app(rt)
        cli = app.test_client()

        r = cli.get("/api/overview")
        self.assertEqual(r.status_code, 200)
        self.assertIn("yolo", r.get_json())

        r_ins = cli.post(
            "/api/roi/inspect",
            json={"agent_id": "pc1", "roi": [0.1, 0.1, 0.5, 0.5], "save_template": True, "template_name": "blue_btn"},
        )
        self.assertEqual(r_ins.status_code, 200)
        data = r_ins.get_json()
        self.assertEqual(data["info"]["template"], "blue_btn.png")
        self.assertIn("blue_btn.png", data["templates"])

        r_dbg = cli.post("/api/test-frame", json={"agent_id": "pc1", "fresh": False})
        self.assertEqual(r_dbg.status_code, 200)
        self.assertTrue(r_dbg.get_json()["ok"])


if __name__ == "__main__":
    unittest.main()
