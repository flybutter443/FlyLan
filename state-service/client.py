"""HTTP client for the ScreenWall State API (/api/state/*)."""

from __future__ import annotations

import json
import time
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass
from typing import Any


@dataclass
class SnapFrame:
    agent_id: str
    jpeg: bytes
    width: int
    height: int
    desktop: str
    window: str
    fetched_at: float


class ScreenWallClient:
    def __init__(self, server: str, token: str, timeout: float = 8.0) -> None:
        self.server = server.rstrip("/")
        self.token = token.strip()
        self.timeout = timeout

    def _headers(self, extra: dict[str, str] | None = None) -> dict[str, str]:
        h = {"Authorization": f"Bearer {self.token}"}
        if extra:
            h.update(extra)
        return h

    def list_agents(self) -> list[dict[str, Any]]:
        url = f"{self.server}/api/state/agents"
        req = urllib.request.Request(url, headers=self._headers(), method="GET")
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            data = json.loads(resp.read().decode("utf-8"))
            return list(data.get("agents") or [])

    def fetch_snap(self, agent_id: str, width: int = 960, quality: int = 75) -> SnapFrame:
        qs = urllib.parse.urlencode({"agent": agent_id, "w": width, "q": quality})
        url = f"{self.server}/api/state/snap?{qs}"
        req = urllib.request.Request(url, headers=self._headers(), method="GET")
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            raw = resp.read()
            w = int(resp.headers.get("X-ScreenWall-Width") or 0)
            h = int(resp.headers.get("X-ScreenWall-Height") or 0)
            desktop = urllib.parse.unquote_plus(resp.headers.get("X-ScreenWall-Desktop") or "")
            window = urllib.parse.unquote_plus(resp.headers.get("X-ScreenWall-Window") or "")
            return SnapFrame(
                agent_id=agent_id,
                jpeg=raw,
                width=w,
                height=h,
                desktop=desktop,
                window=window,
                fetched_at=time.time(),
            )

    def report_states(self, states: dict[str, dict[str, Any] | None]) -> dict[str, Any]:
        url = f"{self.server}/api/state/report"
        body = json.dumps({"states": states}, ensure_ascii=False).encode("utf-8")
        req = urllib.request.Request(
            url,
            data=body,
            headers=self._headers({"Content-Type": "application/json; charset=utf-8"}),
            method="POST",
        )
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            return json.loads(resp.read().decode("utf-8"))
