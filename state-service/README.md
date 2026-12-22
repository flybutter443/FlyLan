# FlyLan 状态识别服务（state-service）

独立运行的轻量状态识别服务，通过 FlyLan 的 `/api/state/*` 接口低频抓取在线电脑的单帧截图，按自定义**纯规则**或 **YOLO 模型**判断目标状态，并实时同步到多屏监看卡片和 FlyButter 控制台列表。

## 快速上手（3 分钟体验）

1. **安装基础依赖**（纯规则模式只需 `Flask` 和 `Pillow`）：
   ```bash
   pip install -r requirements.txt
   ```
2. **启动服务**：
   - 在 FlyButter 控制台「FlyLan 远控 → 状态识别」或独立版 `flylan-server` 启动日志中，复制**接口地址**与**识别令牌**。
   - 运行：
     ```bash
     python app.py --server "http://127.0.0.1:9300" --token "你的识别令牌"
     ```
   - 或者直接双击 `start.bat`，然后打开浏览器访问 `http://127.0.0.1:9310`，在「连接与模型」里填入地址和令牌。
3. **配置与调试规则**：
   - 打开「规则配置与框选」→ 选一台在线电脑 → 点「抓最新画面」
   - 直接在画面上**鼠标拖拽框选区域**，即可一键吸色新建 `roi_color` 规则，或截取小图新建 `roi_template` 规则
   - 点「用当前画面试跑规则」，实时查看每条规则的得分、ROI 框和 YOLO 检测框

## 支持的规则条件

| 类型 | 说明 |
|---|---|
| `desktop` | 匹配 Windows 输入桌面（如 `Winlogon` 锁屏/登录、`Screen-saver`）或前台窗口标题关键词 |
| `black_screen` | 检测全屏或局部区域的暗像素占比（判黑屏） |
| `static_screen` | 连续多秒帧差低于阈值（判卡死 / 挂机停滞） |
| `roi_color` | 归一化区域 `[x1, y1, x2, y2]` 内目标颜色占比 |
| `roi_template` | 归一化区域与已截取模板图片的相似度 |
| `yolo` | 加载自定义 `.onnx` / `.pt` 模型，按类别、置信度、数量与可选 ROI 判定 |

## 启用 YOLO 支持（可选）

纯规则无需安装额外包；需要使用 YOLO 时二选一安装：

```bash
# 方式 1：支持 .pt 和 .onnx（最省心）
pip install ultralytics

# 方式 2：轻量无 PyTorch，支持标准 YOLOv8/v11 导出的 .onnx
pip install onnxruntime numpy
```

然后把 `.onnx` / `.pt` 模型文件放在 `data/models/`（或在 Web 面板「连接与模型」直接上传），新建 YOLO 规则即可。
