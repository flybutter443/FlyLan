"""Pluggable YOLO inference backend supporting ultralytics (.pt/.onnx) and onnxruntime (.onnx)."""

from __future__ import annotations

import json
import os
import threading
from pathlib import Path
from typing import Any

from PIL import Image


def backend_status() -> dict[str, Any]:
    """Report which optional YOLO runtimes are installed in this Python environment."""
    has_ultra = False
    has_ort = False
    has_numpy = False
    try:
        import ultralytics  # noqa: F401
        has_ultra = True
    except Exception:
        pass
    try:
        import onnxruntime  # noqa: F401
        has_ort = True
    except Exception:
        pass
    try:
        import numpy  # noqa: F401
        has_numpy = True
    except Exception:
        pass

    active = "none"
    if has_ultra:
        active = "ultralytics"
    elif has_ort and has_numpy:
        active = "onnxruntime"
    return {
        "available": active != "none",
        "active": active,
        "ultralytics": has_ultra,
        "onnxruntime": has_ort and has_numpy,
        "hint": (
            "已就绪（支持 .pt / .onnx 模型）"
            if active == "ultralytics"
            else "已就绪（onnxruntime，支持标准 YOLOv8/v11 .onnx 模型）"
            if active == "onnxruntime"
            else "未安装 YOLO 运行时。纯规则可直接用；如需 YOLO，请运行 pip install ultralytics 或 pip install onnxruntime numpy"
        ),
    }


def _load_sibling_names(model_path: Path) -> list[str]:
    """Optional class-names file next to an ONNX model (model.names.json or model.txt)."""
    for suffix in (".names.json", ".json"):
        p = model_path.with_suffix(suffix)
        if p.is_file():
            try:
                data = json.loads(p.read_text(encoding="utf-8"))
                if isinstance(data, list):
                    return [str(x) for x in data]
                if isinstance(data, dict):
                    return [str(data[k]) for k in sorted(data, key=lambda x: int(x))]
            except Exception:
                pass
    txt = model_path.with_suffix(".txt")
    if txt.is_file():
        return [line.strip() for line in txt.read_text(encoding="utf-8").splitlines() if line.strip()]
    return []


class _UltralyticsModel:
    def __init__(self, path: Path) -> None:
        from ultralytics import YOLO

        self.model = YOLO(str(path))
        raw_names = getattr(self.model, "names", None) or {}
        if isinstance(raw_names, dict):
            self.names = {int(k): str(v) for k, v in raw_names.items()}
        elif isinstance(raw_names, list):
            self.names = {i: str(v) for i, v in enumerate(raw_names)}
        else:
            self.names = {}

    def predict(self, img: Image.Image, conf: float, names_override: list[str] | None = None) -> list[dict[str, Any]]:
        results = self.model.predict(img, conf=conf, verbose=False)
        if not results:
            return []
        r = results[0]
        w, h = img.size
        if w <= 0 or h <= 0:
            return []
        dets: list[dict[str, Any]] = []
        boxes = getattr(r, "boxes", None)
        if boxes is None:
            return []
        xyxy = boxes.xyxy.tolist()
        confs = boxes.conf.tolist()
        clss = boxes.cls.tolist()
        for box, score, cid in zip(xyxy, confs, clss):
            ci = int(cid)
            if names_override and 0 <= ci < len(names_override):
                cname = names_override[ci]
            else:
                cname = self.names.get(ci, str(ci))
            dets.append(
                {
                    "class_id": ci,
                    "class_name": cname,
                    "conf": round(float(score), 4),
                    "box": [
                        max(0.0, min(1.0, box[0] / w)),
                        max(0.0, min(1.0, box[1] / h)),
                        max(0.0, min(1.0, box[2] / w)),
                        max(0.0, min(1.0, box[3] / h)),
                    ],
                }
            )
        return dets


class _OnnxYoloModel:
    """Lightweight YOLOv8/v11 ONNX Runtime detector (no PyTorch required)."""

    def __init__(self, path: Path) -> None:
        import onnxruntime as ort

        providers = ort.get_available_providers()
        picked = [p for p in ("DmlExecutionProvider", "CUDAExecutionProvider", "CPUExecutionProvider") if p in providers]
        self.session = ort.InferenceSession(str(path), providers=picked or ["CPUExecutionProvider"])
        inp = self.session.get_inputs()[0]
        self.input_name = inp.name
        shape = inp.shape
        self.input_h = int(shape[2]) if len(shape) >= 4 and isinstance(shape[2], int) and shape[2] > 0 else 640
        self.input_w = int(shape[3]) if len(shape) >= 4 and isinstance(shape[3], int) and shape[3] > 0 else 640
        self.names = _load_sibling_names(path)
        meta = self.session.get_modelmeta().custom_metadata_map or {}
        if not self.names and "names" in meta:
            try:
                import ast

                parsed = ast.literal_eval(meta["names"])
                if isinstance(parsed, dict):
                    self.names = [str(parsed[k]) for k in sorted(parsed, key=int)]
                elif isinstance(parsed, list):
                    self.names = [str(x) for x in parsed]
            except Exception:
                pass

    def predict(
        self,
        img: Image.Image,
        conf: float,
        names_override: list[str] | None = None,
        iou_thresh: float = 0.45,
    ) -> list[dict[str, Any]]:
        import numpy as np

        orig_w, orig_h = img.size
        if orig_w <= 0 or orig_h <= 0:
            return []
        scale = min(self.input_w / orig_w, self.input_h / orig_h)
        new_w, new_h = max(1, int(round(orig_w * scale))), max(1, int(round(orig_h * scale)))
        pad_x = (self.input_w - new_w) // 2
        pad_y = (self.input_h - new_h) // 2

        canvas = Image.new("RGB", (self.input_w, self.input_h), (114, 114, 114))
        canvas.paste(img.convert("RGB").resize((new_w, new_h), Image.Resampling.BILINEAR), (pad_x, pad_y))
        arr = np.asarray(canvas, dtype=np.float32) / 255.0
        blob = np.transpose(arr, (2, 0, 1))[None, ...]

        out = self.session.run(None, {self.input_name: blob})[0]
        out = np.squeeze(out, axis=0)
        if out.ndim != 2:
            return []
        # Standard YOLOv8/v11 export is [4+C, N]; transpose to [N, 4+C].
        if out.shape[0] < out.shape[1] and out.shape[0] <= 256:
            out = out.T
        if out.shape[1] < 5:
            return []

        boxes_xywh = out[:, :4]
        scores_mat = out[:, 4:]
        class_ids = np.argmax(scores_mat, axis=1)
        scores = scores_mat[np.arange(len(class_ids)), class_ids]
        mask = scores >= conf
        if not np.any(mask):
            return []

        boxes_xywh = boxes_xywh[mask]
        scores = scores[mask]
        class_ids = class_ids[mask]

        cx, cy, bw, bh = boxes_xywh[:, 0], boxes_xywh[:, 1], boxes_xywh[:, 2], boxes_xywh[:, 3]
        x1 = (cx - bw / 2 - pad_x) / scale
        y1 = (cy - bh / 2 - pad_y) / scale
        x2 = (cx + bw / 2 - pad_x) / scale
        y2 = (cy + bh / 2 - pad_y) / scale
        boxes = np.stack([x1, y1, x2, y2], axis=1)

        keep = _nms(boxes, scores, iou_thresh)
        names = names_override or self.names
        dets: list[dict[str, Any]] = []
        for idx in keep:
            ci = int(class_ids[idx])
            cname = names[ci] if 0 <= ci < len(names) else str(ci)
            bx = boxes[idx]
            dets.append(
                {
                    "class_id": ci,
                    "class_name": cname,
                    "conf": round(float(scores[idx]), 4),
                    "box": [
                        max(0.0, min(1.0, float(bx[0]) / orig_w)),
                        max(0.0, min(1.0, float(bx[1]) / orig_h)),
                        max(0.0, min(1.0, float(bx[2]) / orig_w)),
                        max(0.0, min(1.0, float(bx[3]) / orig_h)),
                    ],
                }
            )
        return dets


def _nms(boxes: Any, scores: Any, iou_thresh: float) -> list[int]:
    import numpy as np

    order = np.argsort(scores)[::-1]
    keep: list[int] = []
    areas = np.maximum(0.0, boxes[:, 2] - boxes[:, 0]) * np.maximum(0.0, boxes[:, 3] - boxes[:, 1])
    while order.size > 0:
        i = int(order[0])
        keep.append(i)
        if order.size == 1:
            break
        rest = order[1:]
        xx1 = np.maximum(boxes[i, 0], boxes[rest, 0])
        yy1 = np.maximum(boxes[i, 1], boxes[rest, 1])
        xx2 = np.minimum(boxes[i, 2], boxes[rest, 2])
        yy2 = np.minimum(boxes[i, 3], boxes[rest, 3])
        inter = np.maximum(0.0, xx2 - xx1) * np.maximum(0.0, yy2 - yy1)
        iou = inter / (areas[i] + areas[rest] - inter + 1e-6)
        order = rest[iou <= iou_thresh]
    return keep


class YoloManager:
    def __init__(self, models_dir: Path) -> None:
        self.models_dir = models_dir
        self._lock = threading.Lock()
        self._cache: dict[str, tuple[float, Any]] = {}

    def resolve_path(self, model_ref: str) -> Path:
        p = Path(model_ref)
        if p.is_absolute():
            return p
        return (self.models_dir / model_ref).resolve()

    def predict(
        self,
        model_ref: str,
        img: Image.Image,
        conf: float = 0.5,
        names_override: list[str] | None = None,
    ) -> list[dict[str, Any]]:
        path = self.resolve_path(model_ref)
        if not path.is_file():
            raise FileNotFoundError(f"找不到模型文件：{model_ref}")
        mtime = os.path.getmtime(path)
        key = str(path)
        with self._lock:
            cached = self._cache.get(key)
            if cached and cached[0] == mtime:
                runner = cached[1]
            else:
                st = backend_status()
                if not st["available"]:
                    raise RuntimeError(st["hint"])
                if st["ultralytics"]:
                    runner = _UltralyticsModel(path)
                else:
                    if path.suffix.lower() != ".onnx":
                        raise RuntimeError("当前仅安装 onnxruntime，只支持 .onnx 模型；加载 .pt 请安装 ultralytics")
                    runner = _OnnxYoloModel(path)
                self._cache[key] = (mtime, runner)
        return runner.predict(img, conf=conf, names_override=names_override)
