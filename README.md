# FlyLan — 局域网多机实时监看与超低延迟远程控制

**FlyLan** 是面向 [FlyButter](https://github.com/flybutter443/FlyButter) 插件生态打造的开源局域网多机远程控制插件（同时支持脱离 FlyButter 独立部署）。

一页同时监看局域网内多台 Windows 电脑的实时画面，点开任意一台即可 1080p60 超低延迟远程控制键鼠、同步剪贴板、拖放/群发文件；外网访问自动切换自适应码率并支持中心 TURN 中转。

---

## 核心特性

- **局域网 WebRTC 直连（不经服务器）**：多屏缩略图默认 `960px · 30fps · 2Mbps`，点开单台即时切换 `1080p · 60fps · 8Mbps`，无人观看时自动停止编码、零空闲消耗。
- **进程内原生全 GPU 零拷贝引擎（v1.2.0）**：Windows 被控端内置纯 Go（`CGO_ENABLED=0`）原生媒体管线——单进程共享一次 **DXGI Desktop Duplication** 抓屏 → **D3D11 VideoProcessor** 显存内缩放与 BT.709 NV12 转换 → **Windows Media Foundation 硬件 MFT**（自动匹配 NVIDIA NVENC / AMD AMF / Intel QSV，支持双显卡笔记本按显示适配器 LUID 精准匹配）直出 H.264 Annex B 喂入 WebRTC，彻底摆脱 `ffmpeg.exe` 子进程管道与 FLV 拆包开销：
  - **零重启热调码率与帧率**：外网丢包自适配或控制台修改画质时，直接通过 `ICodecAPI` 在运行中热改码率并动态调整帧节拍，不断流、不黑屏；分辨率变更亦在进程内毫秒级重建。
  - **响应 WebRTC RTCP PLI/FIR 与切流按需瞬发关键帧**：监听浏览器 PLI/FIR 并在切换小图/高清/控制档位时立即触发硬件 IDR 关键帧，平时拉长周期 GOP（5 秒）大幅提升同等码率下的清晰度与弱网稳定性。
  - **无缝兜底回退**：无硬件编码器、老旧驱动或特殊桌面环境时，自动无感回退至精简 `ffmpeg.exe` 管线（`ddagrab_gpu` → `ddagrab` → `gdigrab` + `libx264`）。
- **Windows 系统服务级控制**：安装为 `FlyLanAgent` 系统服务，**开机即在线**，完整支持 Windows 登录界面、锁屏界面、UAC 提权弹窗及 `Ctrl+Alt+Del`（Session 0 SAS 管道）。
- **外网无缝漫游 + 内置 TURN 中转**：检测到访问端位于局域网外时自动切换外网档位并按丢包/RTT 自适应降码率；NAT 穿透不通时通过 FlyButter 中心内建 STUN/TURN 中转（可配总带宽上限）。
- **生产力控制工具**：双向剪贴板同步、单机/多机批量文件拖放（按落点自动投递到桌面或对应文件夹窗口）、游戏鼠标指针锁定、组合快捷键面板、自定义时段离线消息中心与响铃告警。
- **全面适配 FlyButter 主题风格**：控制台页面与独立多屏监看页自动跟随 FlyButter 亮色 / 暗色 / 樱花 / 暖纸主题及自定义主题色。
- **可扩展状态识别（v1.1.0）**：内置独立令牌鉴权的 `/api/state/*` 接口（按需 Win32 GDI 抓取单帧 JPEG 与桌面/前景窗口信息，未启用时零开销），仓库自带轻量推理服务 [`state-service`](./state-service/README.md)（纯规则与 YOLO 模型），实时将状态标签广播到多屏卡片、状态筛选栏、放大悬浮条与控制台列表。
- **签名校验自动更新 + 局域网 P2P 分发**：被控端跟随 FlyLan 插件版本自动更新，升级包经 [FlyButter-Market](https://github.com/flybutter443/FlyButter-Market) Ed25519 签名校验，同局域网多机自动互传减少中心出口带宽占用。

---

## 架构概览

```text
Windows PC (flylan-agent.exe + ffmpeg.exe)
   │  WebSocket 信令（轻量状态/控制）
   ▼
FlyButter 插件 Worker (flylan-plugin, /p/fly.lan/) ──▶ 浏览器多屏监看与控制页
   ▲                                                        ▲
   └─────────── WebRTC 视频 / 键鼠 / 文件直连（局域网 P2P；外网可选 TURN 中转）───────────┘
```

---

## 快速开始

### 方式 1：作为 FlyButter 插件一键安装（推荐）

开源版 [FlyButter](https://github.com/flybutter443/FlyButter) 默认已接入官方开源插件市场（[FlyButter-Market](https://github.com/flybutter443/FlyButter-Market)）：

1. 在 FlyButter 控制台进入 **插件中心**，找到 **FlyLan 局域网远控** 并点击安装。
2. 打开左侧 **FlyLan 远控** → **添加电脑** → 点击 **下载被控端安装包**（已预填中心地址和令牌）。
3. 将 `FlyLan-agent.zip` 解压到受控 Windows 电脑，双击 `install.bat` 授权管理员安装为系统服务。
4. 几秒后电脑自动上线，点击 **打开多屏监看** 或 **打开远程控制** 即可开始使用。

> **外网中转提示**：如需外网穿透受限网络（如 4G/5G 或企业防火墙），请确保宿主机防火墙/云安全组放行 FlyButter `docker-compose.yml` 中的 `PLUGIN_PORTS_UDP`（默认 `47800-47831`）和 `PLUGIN_PORTS_TCP`（默认 `47800`）。

### 方式 2：独立运行（不依赖 FlyButter）

```bash
# 构建 Windows 独立服务端与被控端压缩包
bash scripts/build-windows.sh
```

或在 Linux / macOS / Windows 直接运行独立服务端：

```bash
go run ./cmd/flylan-server -addr :9300
```

终端会打印只看链接、可控制链接以及被控端连接参数。

---

## 从源码构建与测试

```bash
# 运行全部单元测试与竞态检查
go test -count=1 -race ./...

# 构建 FlyButter 插件包（产出 packages/fly.lan/bin/worker 与 packages/fly.lan/agent/*）
sh scripts/build-packages.sh
```

如需从上游源码重新交叉编译 Windows 版 `ffmpeg.exe`（支持 NVENC / AMF / QSV / Media Foundation / libx264），请参考 [`scripts/build-ffmpeg.sh`](./scripts/build-ffmpeg.sh)。

---

## 开源协议

- FlyLan 自身源码采用 [**Apache License 2.0**](./LICENSE) 协议开源。
- 随 Windows 安装包附带的独立子进程可执行文件 `third_party/ffmpeg/ffmpeg.exe` 遵循 **GNU GPL v2 or later**，详见 [`THIRD_PARTY_NOTICES.md`](./THIRD_PARTY_NOTICES.md) 与 [`third_party/ffmpeg/LICENSE.GPLv2`](./third_party/ffmpeg/LICENSE.GPLv2)。
