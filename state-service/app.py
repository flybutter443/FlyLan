"""Standalone ScreenWall State Recognition Service (pure rules + YOLO)."""

from __future__ import annotations

import argparse
import io
import json
import os
import re
import threading
import time
from pathlib import Path
from typing import Any

from flask import Flask, Response, jsonify, request, send_from_directory
from PIL import Image

from client import ScreenWallClient, SnapFrame
from engine import StateEngine, crop_roi, inspect_roi
from yolo_backend import backend_status

BASE_DIR = Path(__file__).resolve().parent
DATA_DIR = Path(os.environ.get("STATE_SERVICE_DATA", BASE_DIR / "data")).resolve()
UI_DIR = BASE_DIR / "ui"

DEFAULT_CONFIG: dict[str, Any] = {
    "server": "",
    "token": "",
    "interval_sec": 3.0,
    "snap_width": 960,
    "snap_quality": 75,
    "enabled": True,
}


class ServiceRuntime:
    def __init__(self, data_dir: Path, initial_overrides: dict[str, Any] | None = None) -> None:
        self.data_dir = data_dir
        self.data_dir.mkdir(parents=True, exist_ok=True)
        self.config_path = self.data_dir / "config.json"
        self.engine = StateEngine(self.data_dir)

        self._lock = threading.Lock()
        self.config = self._load_config()
        if initial_overrides:
            changed = False
            for k, v in initial_overrides.items():
                if v is not None and v != "":
                    self.config[k] = v
                    changed = True
            if changed:
                self._save_config_locked()

        self.agents: list[dict[str, Any]] = []
        self.frames: dict[str, SnapFrame] = {}
        self.evals: dict[str, dict[str, Any]] = {}
        self.last_poll_at: float = 0.0
        self.last_error: str = ""
        self.poll_count: int = 0
        self._wake = threading.Event()
        self._stop = threading.Event()
        self._thread: threading.Thread | None = None

    def _load_config(self) -> dict[str, Any]:
        cfg = dict(DEFAULT_CONFIG)
        if self.config_path.is_file():
            try:
                raw = json.loads(self.config_path.read_text(encoding="utf-8"))
                if isinstance(raw, dict):
                    cfg.update(raw)
            except Exception:
                pass
        if os.environ.get("FLYLAN_SERVER") or os.environ.get("SCREENWALL_SERVER"):
            cfg["server"] = os.environ.get("FLYLAN_SERVER") or os.environ.get("SCREENWALL_SERVER")
        if os.environ.get("FLYLAN_STATE_TOKEN") or os.environ.get("SCREENWALL_STATE_TOKEN"):
            cfg["token"] = os.environ.get("FLYLAN_STATE_TOKEN") or os.environ.get("SCREENWALL_STATE_TOKEN")
        return cfg

    def _save_config_locked(self) -> None:
        tmp = self.config_path.with_suffix(".tmp")
        tmp.write_text(json.dumps(self.config, ensure_ascii=False, indent=2), encoding="utf-8")
        tmp.replace(self.config_path)

    def get_config(self) -> dict[str, Any]:
        with self._lock:
            return dict(self.config)

    def update_config(self, patch: dict[str, Any]) -> dict[str, Any]:
        with self._lock:
            if "server" in patch:
                self.config["server"] = str(patch["server"] or "").strip().rstrip("/")
            if "token" in patch:
                self.config["token"] = str(patch["token"] or "").strip()
            if "interval_sec" in patch:
                iv = float(patch["interval_sec"])
                self.config["interval_sec"] = max(1.0, min(60.0, iv))
            if "snap_width" in patch:
                w = int(patch["snap_width"])
                self.config["snap_width"] = max(320, min(1920, w))
            if "snap_quality" in patch:
                q = int(patch["snap_quality"])
                self.config["snap_quality"] = max(30, min(95, q))
            if "enabled" in patch:
                self.config["enabled"] = bool(patch["enabled"])
            self._save_config_locked()
            cfg = dict(self.config)
        self.trigger_poll()
        return cfg

    def _client(self) -> ScreenWallClient | None:
        cfg = self.get_config()
        if not cfg.get("server") or not cfg.get("token"):
            return None
        return ScreenWallClient(cfg["server"], cfg["token"])

    def start(self) -> None:
        if self._thread and self._thread.is_alive():
            return
        self._stop.clear()
        self._thread = threading.Thread(target=self._loop, name="state-poller", daemon=True)
        self._thread.start()

    def stop(self) -> None:
        self._stop.set()
        self._wake.set()

    def trigger_poll(self) -> None:
        self._wake.set()

    def _loop(self) -> None:
        while not self._stop.is_set():
            cfg = self.get_config()
            if cfg.get("enabled") and cfg.get("server") and cfg.get("token"):
                self.poll_once()
            self._wake.wait(timeout=max(1.0, float(cfg.get("interval_sec") or 3.0)))
            self._wake.clear()

    def poll_once(self) -> dict[str, Any]:
        client = self._client()
        if client is None:
            with self._lock:
                self.last_error = "尚未配置屏幕墙接口地址和识别令牌"
            return {"ok": False, "error": "not configured"}

        cfg = self.get_config()
        snap_w = int(cfg.get("snap_width") or 960)
        snap_q = int(cfg.get("snap_quality") or 75)
        try:
            agents = client.list_agents()
        except Exception as exc:
            with self._lock:
                self.last_error = f"连接屏幕墙失败：{exc}"
                self.last_poll_at = time.time()
            return {"ok": False, "error": str(exc)}

        report_batch: dict[str, dict[str, Any] | None] = {}
        eval_snap: dict[str, dict[str, Any]] = {}
        err_notes: list[str] = []

        for ag in agents:
            aid = str(ag.get("id") or "")
            if not aid or not ag.get("online"):
                continue
            try:
                frame = client.fetch_snap(aid, width=snap_w, quality=snap_q)
                res = self.engine.evaluate(frame, ag, debug=False)
                report_batch[aid] = res.state
                with self._lock:
                    self.frames[aid] = frame
                eval_snap[aid] = {
                    "state": res.state,
                    "matched_rule": res.matched_rule,
                    "elapsed_ms": res.elapsed_ms,
                    "desktop": frame.desktop,
                    "window": frame.window,
                    "width": frame.width,
                    "height": frame.height,
                    "fetched_at": int(frame.fetched_at * 1000),
                }
            except Exception as exc:
                err_notes.append(f"{ag.get('alias') or ag.get('name') or aid}: {exc}")

        if report_batch:
            try:
                client.report_states(report_batch)
            except Exception as exc:
                err_notes.append(f"上报状态失败: {exc}")

        # Merge reported states locally so the dashboard reflects them immediately.
        for ag in agents:
            aid = str(ag.get("id") or "")
            if aid in report_batch:
                ag["state"] = report_batch[aid]

        with self._lock:
            self.agents = agents
            for aid, ev in eval_snap.items():
                self.evals[aid] = ev
            self.last_poll_at = time.time()
            self.poll_count += 1
            self.last_error = "；".join(err_notes[:3])

        return {"ok": not err_notes, "online": len(eval_snap), "error": "；".join(err_notes[:3])}

    def fetch_or_cached_frame(self, agent_id: str, fresh: bool = False) -> SnapFrame:
        if not fresh:
            with self._lock:
                f = self.frames.get(agent_id)
                if f is not None:
                    return f
        client = self._client()
        if client is None:
            raise RuntimeError("尚未配置屏幕墙接口地址和识别令牌")
        cfg = self.get_config()
        f = client.fetch_snap(agent_id, width=int(cfg.get("snap_width") or 960), quality=int(cfg.get("snap_quality") or 75))
        with self._lock:
            self.frames[agent_id] = f
        return f

    def list_templates(self) -> list[str]:
        return sorted(p.name for p in self.engine.templates_dir.iterdir() if p.is_file() and p.suffix.lower() in (".png", ".jpg", ".jpeg"))

    def list_models(self) -> list[str]:
        return sorted(p.name for p in self.engine.models_dir.iterdir() if p.is_file() and p.suffix.lower() in (".onnx", ".pt"))

    def overview(self) -> dict[str, Any]:
        with self._lock:
            cfg = dict(self.config)
            agents = json.loads(json.dumps(self.agents))
            evals = json.loads(json.dumps(self.evals))
            last_poll = int(self.last_poll_at * 1000) if self.last_poll_at else 0
            last_err = self.last_error
            polls = self.poll_count
        return {
            "config": cfg,
            "yolo": backend_status(),
            "agents": agents,
            "evals": evals,
            "last_poll_at": last_poll,
            "last_error": last_err,
            "poll_count": polls,
            "templates": self.list_templates(),
            "models": self.list_models(),
        }


def create_app(runtime: ServiceRuntime) -> Flask:
    app = Flask(__name__, static_folder=None)
    app.config["MAX_CONTENT_LENGTH"] = 200 * 1024 * 1024  # allow YOLO .onnx/.pt uploads

    @app.get("/")
    def index() -> Response:
        return send_from_directory(UI_DIR, "index.html")

    @app.get("/api/overview")
    def api_overview() -> Response:
        return jsonify(runtime.overview())

    @app.post("/api/config")
    def api_config() -> Response:
        body = request.get_json(silent=True) or {}
        cfg = runtime.update_config(body)
        res = runtime.poll_once() if cfg.get("server") and cfg.get("token") else {"ok": True}
        return jsonify({"ok": True, "config": cfg, "poll": res})

    @app.post("/api/poll-now")
    def api_poll_now() -> Response:
        return jsonify(runtime.poll_once())

    @app.get("/api/snap/<agent_id>")
    def api_snap(agent_id: str) -> Response:
        fresh = request.args.get("fresh") == "1"
        try:
            frame = runtime.fetch_or_cached_frame(agent_id, fresh=fresh)
        except Exception as exc:
            return jsonify({"error": str(exc)}), 502
        resp = Response(frame.jpeg, mimetype="image/jpeg")
        resp.headers["Cache-Control"] = "no-store"
        resp.headers["X-Frame-Width"] = str(frame.width)
        resp.headers["X-Frame-Height"] = str(frame.height)
        resp.headers["X-Frame-Desktop"] = frame.desktop
        return resp

    @app.get("/api/rules")
    def api_get_rules() -> Response:
        return jsonify(runtime.engine.get_rules())

    @app.post("/api/rules")
    def api_save_rules() -> Response:
        body = request.get_json(silent=True)
        try:
            saved = runtime.engine.save_rules(body)
        except Exception as exc:
            return jsonify({"error": str(exc)}), 400
        runtime.trigger_poll()
        return jsonify({"ok": True, "rules": saved})

    @app.post("/api/roi/inspect")
    def api_roi_inspect() -> Response:
        body = request.get_json(silent=True) or {}
        agent_id = str(body.get("agent_id") or "").strip()
        roi = body.get("roi")
        if not agent_id or not isinstance(roi, list) or len(roi) != 4:
            return jsonify({"error": "需要 agent_id 和 4 位 roi 坐标"}), 400
        try:
            frame = runtime.fetch_or_cached_frame(agent_id, fresh=False)
            img = Image.open(io.BytesIO(frame.jpeg)).convert("RGB")
            info = inspect_roi(img, roi)
            tpl_name = ""
            if body.get("save_template"):
                raw_name = str(body.get("template_name") or "").strip()
                slug = re.sub(r"[^a-zA-Z0-9_\-\u4e00-\u9fff]+", "_", raw_name).strip("_")
                if not slug:
                    slug = f"tpl_{int(time.time())}"
                tpl_name = f"{slug}.png"
                crop_roi(img, roi).save(runtime.engine.templates_dir / tpl_name, format="PNG")
                info["template"] = tpl_name
            return jsonify({"ok": True, "info": info, "templates": runtime.list_templates()})
        except Exception as exc:
            return jsonify({"error": str(exc)}), 500

    @app.post("/api/test-frame")
    def api_test_frame() -> Response:
        body = request.get_json(silent=True) or {}
        agent_id = str(body.get("agent_id") or "").strip()
        fresh = bool(body.get("fresh"))
        if not agent_id:
            return jsonify({"error": "请选择一台在线电脑"}), 400
        try:
            frame = runtime.fetch_or_cached_frame(agent_id, fresh=fresh)
            agent_info = next((a for a in runtime.agents if a.get("id") == agent_id), None)
            res = runtime.engine.evaluate(frame, agent_info, debug=True)
            return jsonify(
                {
                    "ok": True,
                    "state": res.state,
                    "matched_rule": res.matched_rule,
                    "rules": res.rule_results,
                    "detections": res.detections,
                    "elapsed_ms": res.elapsed_ms,
                    "frame": {
                        "width": frame.width,
                        "height": frame.height,
                        "desktop": frame.desktop,
                        "window": frame.window,
                        "fetched_at": int(frame.fetched_at * 1000),
                    },
                }
            )
        except Exception as exc:
            return jsonify({"error": str(exc)}), 500

    @app.post("/api/models/upload")
    def api_upload_model() -> Response:
        f = request.files.get("file")
        if not f or not f.filename:
            return jsonify({"error": "请选择模型文件（.onnx / .pt / .txt / .json）"}), 400
        safe = Path(f.filename).name
        if Path(safe).suffix.lower() not in (".onnx", ".pt", ".txt", ".json"):
            return jsonify({"error": "仅支持 .onnx、.pt 或类别映射 .txt / .json"}), 400
        dst = runtime.engine.models_dir / safe
        f.save(dst)
        return jsonify({"ok": True, "filename": safe, "models": runtime.list_models()})

    @app.get("/templates/<path:name>")
    def serve_template(name: str) -> Response:
        return send_from_directory(runtime.engine.templates_dir, Path(name).name)

    return app


def main() -> None:
    parser = argparse.ArgumentParser(description="ScreenWall 独立状态识别服务（纯规则 + YOLO）")
    parser.add_argument("--server", default="", help="屏幕墙接口地址，如 http://127.0.0.1:9300 或 https://中心/p/screen.wall")
    parser.add_argument("--token", default="", help="屏幕墙「状态识别」识别令牌")
    parser.add_argument("--interval", type=float, default=None, help="轮询间隔秒数（默认 3）")
    parser.add_argument("--host", default="127.0.0.1", help="Web 面板监听地址（默认 127.0.0.1）")
    parser.add_argument("--port", type=int, default=9310, help="Web 面板监听端口（默认 9310）")
    parser.add_argument("--data", default=str(DATA_DIR), help="规则、模板和模型存放目录")
    args = parser.parse_args()

    overrides: dict[str, Any] = {}
    if args.server:
        overrides["server"] = args.server
    if args.token:
        overrides["token"] = args.token
    if args.interval is not None:
        overrides["interval_sec"] = args.interval

    rt = ServiceRuntime(Path(args.data), initial_overrides=overrides)
    rt.start()
    app = create_app(rt)
    print(f"\n屏幕墙状态识别服务已启动：http://{args.host}:{args.port}\n数据目录：{rt.data_dir}\n")
    app.run(host=args.host, port=args.port, debug=False, threaded=True)


if __name__ == "__main__":
    main()
