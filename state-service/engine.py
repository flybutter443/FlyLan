"""Customisable rule + YOLO state recognition engine."""

from __future__ import annotations

import io
import json
import threading
import time
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any

from PIL import Image, ImageChops, ImageStat

from client import SnapFrame
from yolo_backend import YoloManager

VALID_TONES = ("good", "info", "warn", "bad", "muted")

DEFAULT_RULES_DOC: dict[str, Any] = {
    "default_state": {
        "label": "正常",
        "tone": "good",
        "detail": "未命中异常或特殊状态规则",
    },
    "rules": [
        {
            "id": "r_lock",
            "name": "锁屏 / 登录界面",
            "enabled": True,
            "label": "锁屏",
            "tone": "muted",
            "confirm": 1,
            "match": "all",
            "agents": [],
            "conditions": [
                {"type": "desktop", "desktop": "Winlogon", "window_contains": ""}
            ],
        },
        {
            "id": "r_black",
            "name": "黑屏检测",
            "enabled": True,
            "label": "黑屏",
            "tone": "bad",
            "confirm": 2,
            "match": "all",
            "agents": [],
            "conditions": [
                {"type": "black_screen", "max_brightness": 16, "dark_ratio": 0.96}
            ],
        },
        {
            "id": "r_static",
            "name": "画面长时间静止（示例，默认关闭）",
            "enabled": False,
            "label": "静止",
            "tone": "warn",
            "confirm": 1,
            "match": "all",
            "agents": [],
            "conditions": [
                {"type": "static_screen", "diff_threshold": 2.0, "min_seconds": 60}
            ],
        },
    ],
}


def parse_hex_color(s: str) -> tuple[int, int, int]:
    s = (s or "").strip().lstrip("#")
    if len(s) == 3:
        s = "".join(c * 2 for c in s)
    if len(s) != 6:
        raise ValueError(f"无效颜色值: {s!r}")
    return int(s[0:2], 16), int(s[2:4], 16), int(s[4:6], 16)


def crop_roi(img: Image.Image, roi: list[float] | None) -> Image.Image:
    w, h = img.size
    if not roi or len(roi) != 4:
        return img
    x1, y1, x2, y2 = [float(v) for v in roi]
    x1, x2 = max(0.0, min(1.0, min(x1, x2))), max(0.0, min(1.0, max(x1, x2)))
    y1, y2 = max(0.0, min(1.0, min(y1, y2))), max(0.0, min(1.0, max(y1, y2)))
    px1, py1 = int(round(x1 * w)), int(round(y1 * h))
    px2, py2 = max(px1 + 1, int(round(x2 * w))), max(py1 + 1, int(round(y2 * h)))
    px2, py2 = min(w, px2), min(h, py2)
    px1, py1 = min(px1, max(0, px2 - 1)), min(py1, max(0, py2 - 1))
    return img.crop((px1, py1, px2, py2))


def inspect_roi(img: Image.Image, roi: list[float]) -> dict[str, Any]:
    """Return average hex color and brightness for a normalized ROI crop."""
    patch = crop_roi(img, roi).convert("RGB")
    stat = ImageStat.Stat(patch)
    r, g, b = [int(round(v)) for v in stat.mean[:3]]
    gray = int(round(ImageStat.Stat(patch.convert("L")).mean[0]))
    return {
        "hex": f"#{r:02x}{g:02x}{b:02x}",
        "rgb": [r, g, b],
        "brightness": gray,
        "size": [patch.width, patch.height],
    }


@dataclass
class _AgentMemory:
    prev_thumb: Image.Image | None = None
    last_motion_at: float = 0.0
    last_diff: float = 999.0
    pending_key: str = ""
    pending_hits: int = 0
    committed_state: dict[str, Any] | None = None


@dataclass
class EvalResult:
    state: dict[str, Any] | None
    matched_rule: str
    rule_results: list[dict[str, Any]] = field(default_factory=list)
    detections: list[dict[str, Any]] = field(default_factory=list)
    elapsed_ms: int = 0


class StateEngine:
    def __init__(self, data_dir: Path) -> None:
        self.data_dir = data_dir
        self.rules_path = data_dir / "rules.json"
        self.templates_dir = data_dir / "templates"
        self.models_dir = data_dir / "models"
        self.templates_dir.mkdir(parents=True, exist_ok=True)
        self.models_dir.mkdir(parents=True, exist_ok=True)
        self.yolo = YoloManager(self.models_dir)

        self._lock = threading.Lock()
        self._doc: dict[str, Any] = {}
        self._mem: dict[str, _AgentMemory] = {}
        self._tpl_cache: dict[str, tuple[float, Image.Image]] = {}
        self.load_rules()

    def load_rules(self) -> dict[str, Any]:
        with self._lock:
            if not self.rules_path.is_file():
                self._doc = json.loads(json.dumps(DEFAULT_RULES_DOC))
                self._save_locked()
            else:
                self._doc = json.loads(self.rules_path.read_text(encoding="utf-8"))
            return json.loads(json.dumps(self._doc))

    def get_rules(self) -> dict[str, Any]:
        with self._lock:
            return json.loads(json.dumps(self._doc))

    def save_rules(self, doc: dict[str, Any]) -> dict[str, Any]:
        if not isinstance(doc, dict):
            raise ValueError("规则配置必须是 JSON 对象")
        rules = doc.get("rules")
        if not isinstance(rules, list):
            raise ValueError("rules 必须是数组")
        clean_rules: list[dict[str, Any]] = []
        for idx, r in enumerate(rules):
            if not isinstance(r, dict):
                raise ValueError(f"第 {idx + 1} 条规则格式错误")
            tone = str(r.get("tone") or "muted")
            if tone not in VALID_TONES:
                tone = "muted"
            conds = r.get("conditions")
            if not isinstance(conds, list) or not conds:
                raise ValueError(f"规则「{r.get('name') or idx + 1}」至少需要 1 个条件")
            clean_rules.append(
                {
                    "id": str(r.get("id") or f"r_{idx + 1}"),
                    "name": str(r.get("name") or r.get("label") or f"规则 {idx + 1}"),
                    "enabled": bool(r.get("enabled", True)),
                    "label": str(r.get("label") or "").strip(),
                    "tone": tone,
                    "confirm": max(1, min(20, int(r.get("confirm") or 1))),
                    "match": "any" if r.get("match") == "any" else "all",
                    "agents": [str(x).strip() for x in (r.get("agents") or []) if str(x).strip()],
                    "conditions": conds,
                }
            )
        ds = doc.get("default_state")
        clean_default = None
        if isinstance(ds, dict) and str(ds.get("label") or "").strip():
            dtone = str(ds.get("tone") or "muted")
            clean_default = {
                "label": str(ds.get("label")).strip(),
                "tone": dtone if dtone in VALID_TONES else "muted",
                "detail": str(ds.get("detail") or "").strip(),
            }
        with self._lock:
            self._doc = {"default_state": clean_default, "rules": clean_rules}
            self._mem.clear()
            self._save_locked()
            return json.loads(json.dumps(self._doc))

    def _save_locked(self) -> None:
        tmp = self.rules_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self._doc, ensure_ascii=False, indent=2), encoding="utf-8")
        tmp.replace(self.rules_path)

    def _load_template(self, name: str) -> Image.Image:
        safe = Path(name).name
        p = self.templates_dir / safe
        if not p.is_file():
            raise FileNotFoundError(f"找不到模板图片：{safe}")
        mtime = p.stat().st_mtime
        cached = self._tpl_cache.get(safe)
        if cached and cached[0] == mtime:
            return cached[1]
        img = Image.open(p).convert("RGB")
        self._tpl_cache[safe] = (mtime, img)
        return img

    def evaluate(
        self,
        frame: SnapFrame,
        agent_info: dict[str, Any] | None = None,
        *,
        debug: bool = False,
        now: float | None = None,
    ) -> EvalResult:
        """Evaluate rules against a snapshot.

        When debug=False, updates motion memory and debounce counters for live
        polling. When debug=True, runs every rule without mutating live state.
        """
        t0 = time.perf_counter()
        ts = now if now is not None else frame.fetched_at
        img = Image.open(io.BytesIO(frame.jpeg)).convert("RGB")
        doc = self.get_rules()

        with self._lock:
            mem = self._mem.setdefault(frame.agent_id, _AgentMemory(last_motion_at=ts))
            thumb = img.convert("L").resize((160, 90), Image.Resampling.BILINEAR)
            if mem.prev_thumb is not None:
                diff_img = ImageChops.difference(mem.prev_thumb, thumb)
                frame_diff = float(ImageStat.Stat(diff_img).mean[0])
            else:
                frame_diff = 999.0
            if not debug:
                mem.prev_thumb = thumb
                mem.last_diff = frame_diff
                # Update last_motion_at using the tightest active static threshold (or default 2.5).
                motion_floor = self._motion_floor(doc)
                if frame_diff > motion_floor or mem.last_motion_at == 0.0:
                    mem.last_motion_at = ts
            static_seconds = max(0.0, ts - mem.last_motion_at)

        yolo_cache: dict[tuple[str, float, tuple[str, ...]], list[dict[str, Any]]] = {}
        all_detections: list[dict[str, Any]] = []
        rule_results: list[dict[str, Any]] = []
        winner: dict[str, Any] | None = None
        winner_detail = ""
        winner_conf = 0.0

        agent_names = {frame.agent_id}
        if agent_info:
            for k in ("name", "alias"):
                v = str(agent_info.get(k) or "").strip()
                if v:
                    agent_names.add(v)

        for rule in doc.get("rules") or []:
            if not rule.get("enabled", True):
                if debug:
                    rule_results.append(
                        {
                            "id": rule["id"],
                            "name": rule["name"],
                            "label": rule["label"],
                            "tone": rule["tone"],
                            "enabled": False,
                            "matched": False,
                            "conditions": [],
                            "summary": "已停用",
                        }
                    )
                continue

            targets = rule.get("agents") or []
            if targets and not any(t in agent_names for t in targets):
                if debug:
                    rule_results.append(
                        {
                            "id": rule["id"],
                            "name": rule["name"],
                            "label": rule["label"],
                            "tone": rule["tone"],
                            "enabled": True,
                            "matched": False,
                            "conditions": [],
                            "summary": "不适用于当前电脑",
                        }
                    )
                continue

            cond_results: list[dict[str, Any]] = []
            mode = rule.get("match", "all")
            for cond in rule.get("conditions") or []:
                cr = self._eval_condition(
                    cond,
                    img=img,
                    frame=frame,
                    frame_diff=frame_diff,
                    static_seconds=static_seconds,
                    yolo_cache=yolo_cache,
                    all_detections=all_detections,
                )
                cond_results.append(cr)

            matched = all(c["matched"] for c in cond_results) if mode == "all" else any(c["matched"] for c in cond_results)
            confs = [c["score"] for c in cond_results if c["matched"] and isinstance(c.get("score"), (int, float))]
            score = round(sum(confs) / len(confs), 3) if confs else 0.0
            summary = "；".join(c["detail"] for c in cond_results if c.get("detail"))

            rule_results.append(
                {
                    "id": rule["id"],
                    "name": rule["name"],
                    "label": rule["label"],
                    "tone": rule["tone"],
                    "enabled": True,
                    "matched": matched,
                    "score": score,
                    "conditions": cond_results,
                    "summary": summary,
                }
            )
            if matched and winner is None:
                winner = rule
                winner_detail = summary
                winner_conf = score
                if not debug:
                    break

        candidate_key = ""
        candidate_state: dict[str, Any] | None = None
        confirm_need = 1
        if winner is not None and winner.get("label"):
            candidate_key = f"rule:{winner['id']}"
            confirm_need = int(winner.get("confirm") or 1)
            candidate_state = {
                "label": winner["label"],
                "tone": winner["tone"],
                "detail": winner_detail,
                "rule": winner["name"],
                "confidence": winner_conf,
            }
        else:
            ds = doc.get("default_state")
            if isinstance(ds, dict) and ds.get("label"):
                candidate_key = "default"
                candidate_state = {
                    "label": ds["label"],
                    "tone": ds.get("tone") or "muted",
                    "detail": ds.get("detail") or "",
                    "rule": "默认状态",
                    "confidence": 0.0,
                }

        final_state = candidate_state
        if not debug:
            with self._lock:
                mem = self._mem[frame.agent_id]
                if candidate_key == mem.pending_key:
                    mem.pending_hits += 1
                else:
                    mem.pending_key = candidate_key
                    mem.pending_hits = 1
                if mem.pending_hits >= confirm_need:
                    mem.committed_state = candidate_state
                final_state = mem.committed_state if mem.committed_state is not None else candidate_state

        elapsed = int((time.perf_counter() - t0) * 1000)
        return EvalResult(
            state=final_state,
            matched_rule=winner["name"] if winner else ("默认状态" if candidate_state else ""),
            rule_results=rule_results,
            detections=all_detections,
            elapsed_ms=elapsed,
        )

    def _motion_floor(self, doc: dict[str, Any]) -> float:
        floors: list[float] = []
        for r in doc.get("rules") or []:
            if not r.get("enabled", True):
                continue
            for c in r.get("conditions") or []:
                if c.get("type") == "static_screen":
                    floors.append(float(c.get("diff_threshold") or 2.5))
        return min(floors) if floors else 2.5

    def _eval_condition(
        self,
        cond: dict[str, Any],
        *,
        img: Image.Image,
        frame: SnapFrame,
        frame_diff: float,
        static_seconds: float,
        yolo_cache: dict[tuple[str, float, tuple[str, ...]], list[dict[str, Any]]],
        all_detections: list[dict[str, Any]],
    ) -> dict[str, Any]:
        ctype = str(cond.get("type") or "")
        try:
            if ctype == "desktop":
                return self._cond_desktop(cond, frame)
            if ctype == "black_screen":
                return self._cond_black(cond, img)
            if ctype == "static_screen":
                return self._cond_static(cond, frame_diff, static_seconds)
            if ctype == "roi_color":
                return self._cond_roi_color(cond, img)
            if ctype == "roi_template":
                return self._cond_roi_template(cond, img)
            if ctype == "yolo":
                return self._cond_yolo(cond, img, yolo_cache, all_detections)
            return {"type": ctype, "matched": False, "score": 0.0, "detail": f"未知条件类型：{ctype}"}
        except Exception as exc:
            return {"type": ctype, "matched": False, "score": 0.0, "detail": f"错误：{exc}"}

    def _cond_desktop(self, cond: dict[str, Any], frame: SnapFrame) -> dict[str, Any]:
        want_desk = str(cond.get("desktop") or "").strip()
        want_win = str(cond.get("window_contains") or "").strip()
        if not want_desk and not want_win:
            return {"type": "desktop", "matched": False, "score": 0.0, "detail": "未填写桌面名或窗口关键词"}
        ok = True
        notes: list[str] = []
        if want_desk:
            m = frame.desktop.lower() == want_desk.lower()
            ok = ok and m
            notes.append(f"桌面={frame.desktop or '未知'}(期望 {want_desk})")
        if want_win:
            m = want_win.lower() in frame.window.lower()
            ok = ok and m
            notes.append(f"窗口={frame.window or '未知'}(含 {want_win})")
        return {"type": "desktop", "matched": ok, "score": 1.0 if ok else 0.0, "detail": "，".join(notes)}

    def _cond_black(self, cond: dict[str, Any], img: Image.Image) -> dict[str, Any]:
        max_b = max(0, min(255, int(cond.get("max_brightness", 16))))
        need_ratio = max(0.0, min(1.0, float(cond.get("dark_ratio", 0.96))))
        patch = crop_roi(img, cond.get("roi")).convert("L")
        if patch.width > 160 or patch.height > 90:
            patch = patch.resize((min(160, patch.width), min(90, patch.height)), Image.Resampling.BILINEAR)
        hist = patch.histogram()
        total = max(1, sum(hist))
        dark = sum(hist[: max_b + 1])
        ratio = dark / total
        mean_b = float(ImageStat.Stat(patch).mean[0])
        ok = ratio >= need_ratio
        return {
            "type": "black_screen",
            "matched": ok,
            "score": round(ratio, 3),
            "detail": f"暗像素占比 {ratio * 100:.1f}%（平均亮度 {mean_b:.1f}，阈值≥{need_ratio * 100:.0f}%）",
        }

    def _cond_static(self, cond: dict[str, Any], frame_diff: float, static_seconds: float) -> dict[str, Any]:
        diff_th = float(cond.get("diff_threshold", 2.0))
        min_sec = float(cond.get("min_seconds", 60))
        ok = frame_diff <= diff_th and static_seconds >= min_sec
        return {
            "type": "static_screen",
            "matched": ok,
            "score": round(min(1.0, static_seconds / max(1.0, min_sec)), 3),
            "detail": f"帧差 {frame_diff:.2f}，已静止 {int(static_seconds)}s（阈值 {int(min_sec)}s）",
        }

    def _cond_roi_color(self, cond: dict[str, Any], img: Image.Image) -> dict[str, Any]:
        roi = cond.get("roi")
        tr, tg, tb = parse_hex_color(str(cond.get("color") or "#000000"))
        tol = max(0, min(255, int(cond.get("tolerance", 35))))
        min_ratio = max(0.0, min(1.0, float(cond.get("min_ratio", 0.4))))
        patch = crop_roi(img, roi).convert("RGB")
        if patch.width > 96 or patch.height > 96:
            scale = min(96 / patch.width, 96 / patch.height)
            patch = patch.resize((max(1, int(patch.width * scale)), max(1, int(patch.height * scale))), Image.Resampling.BILINEAR)
        data = patch.tobytes()
        total = max(1, len(data) // 3)
        hits = 0
        for i in range(0, len(data), 3):
            if abs(data[i] - tr) <= tol and abs(data[i + 1] - tg) <= tol and abs(data[i + 2] - tb) <= tol:
                hits += 1
        ratio = hits / total
        ok = ratio >= min_ratio
        return {
            "type": "roi_color",
            "matched": ok,
            "score": round(ratio, 3),
            "roi": roi,
            "detail": f"区域颜色命中 {ratio * 100:.1f}%（目标 #{tr:02x}{tg:02x}{tb:02x} ±{tol}，阈值≥{min_ratio * 100:.0f}%）",
        }

    def _cond_roi_template(self, cond: dict[str, Any], img: Image.Image) -> dict[str, Any]:
        roi = cond.get("roi")
        tpl_name = str(cond.get("template") or "").strip()
        if not tpl_name:
            return {"type": "roi_template", "matched": False, "score": 0.0, "detail": "未指定模板文件"}
        min_sim = max(0.0, min(1.0, float(cond.get("min_similarity", 0.85))))
        tpl = self._load_template(tpl_name)
        patch = crop_roi(img, roi).convert("RGB")
        tw, th = min(96, max(8, tpl.width)), min(96, max(8, tpl.height))
        a = patch.resize((tw, th), Image.Resampling.BILINEAR)
        b = tpl.resize((tw, th), Image.Resampling.BILINEAR)
        diff = ImageChops.difference(a, b)
        mean_diff = sum(ImageStat.Stat(diff).mean[:3]) / 3.0
        sim = max(0.0, min(1.0, 1.0 - mean_diff / 255.0))
        ok = sim >= min_sim
        return {
            "type": "roi_template",
            "matched": ok,
            "score": round(sim, 3),
            "roi": roi,
            "detail": f"模板「{tpl_name}」相似度 {sim * 100:.1f}%（阈值≥{min_sim * 100:.0f}%）",
        }

    def _cond_yolo(
        self,
        cond: dict[str, Any],
        img: Image.Image,
        yolo_cache: dict[tuple[str, float, tuple[str, ...]], list[dict[str, Any]]],
        all_detections: list[dict[str, Any]],
    ) -> dict[str, Any]:
        model_ref = str(cond.get("model") or "").strip()
        if not model_ref:
            return {"type": "yolo", "matched": False, "score": 0.0, "detail": "未指定 YOLO 模型文件"}
        min_conf = max(0.05, min(0.99, float(cond.get("min_conf", 0.5))))
        min_count = max(1, int(cond.get("min_count", 1)))
        want_classes = [str(c).strip().lower() for c in (cond.get("classes") or []) if str(c).strip()]
        names_override = [str(x).strip() for x in (cond.get("names") or []) if str(x).strip()] or None
        roi = cond.get("roi")

        cache_key = (model_ref, min_conf, tuple(names_override or ()))
        if cache_key not in yolo_cache:
            dets = self.yolo.predict(model_ref, img, conf=min_conf, names_override=names_override)
            yolo_cache[cache_key] = dets
            all_detections.extend(dets)
        dets = yolo_cache[cache_key]

        matched_dets: list[dict[str, Any]] = []
        for d in dets:
            if want_classes:
                cname = str(d.get("class_name", "")).lower()
                cid = str(d.get("class_id", ""))
                if cname not in want_classes and cid not in want_classes:
                    continue
            if roi and len(roi) == 4:
                x1, y1, x2, y2 = [float(v) for v in roi]
                rx1, rx2 = min(x1, x2), max(x1, x2)
                ry1, ry2 = min(y1, y2), max(y1, y2)
                bx1, by1, bx2, by2 = d["box"]
                cx, cy = (bx1 + bx2) / 2, (by1 + by2) / 2
                if not (rx1 <= cx <= rx2 and ry1 <= cy <= ry2):
                    continue
            matched_dets.append(d)

        ok = len(matched_dets) >= min_count
        best_conf = max((d["conf"] for d in matched_dets), default=0.0)
        cls_desc = ",".join(want_classes) if want_classes else "任意类别"
        return {
            "type": "yolo",
            "matched": ok,
            "score": round(best_conf, 3),
            "roi": roi,
            "detail": f"YOLO({model_ref}) 检测到 {len(matched_dets)} 个[{cls_desc}]（阈值≥{min_count}，最高置信度 {best_conf * 100:.0f}%）",
        }
