<p align="center"><img src="./custom_components/ha_family_agent/brand/icon@2x.png" width="144" alt="HA Family Agent 图标"></p>

# HA Family Agent

[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](./LICENSE)

[English](./README.md) | 简体中文

**HA Family Agent** 是一套面向 **Home Assistant** 的开源**家庭语音 AI 助手完整方案**，包含轻量级 Go Hub、极薄 HA 集成、ESP32-S3 节点固件、Linux 卫星端与唤醒词训练工具箱。它将分布在全屋多个房间的语音节点组织成协同工作的 **家庭（Household）** 智能体网络——在保留 Home Assistant 确定性设备控制与安全守卫的同时，提供多房间就近唤醒、多成员隐私隔离、分层记忆、主动定时提醒/通告，以及低延迟流式语音交互能力。

> **项目当前状态**：四大支柱均已完成实现并通过离线全链路验证：Go 核心中心（`go test -race ./...` 与 `CGO_ENABLED=0` 双架构交叉编译）、零依赖极薄 HACS 集成（`pytest`）、支持内置加密 OTA 与 `nodelink` 的 Waveshare ESP32-S3 通用固件包（`esphome config`），以及 Recipe 驱动的 `wakeword/` 工具箱（`pytest`）。

---

## 核心特性

- **专为受限 24/7 HAOS 虚拟机设计**：单预编译 Go 二进制运行（常驻内存约 20–45 MB），单文件 SQLite WAL 存储——无需本地 GPU，无需额外维护 Redis / Postgres / 向量库容器，**不在 HAOS 上进行任何编译**。
- **多房间与大区多节点就近唤醒**：支持在客厅/餐厅等开放大区放置多个 **节点（Node）** 并编入同一个 **声学邻近组（Acoustic Group）**，按相对本底噪声的最高语音信噪比（SNR，通常即离说话人最近）仅激活单个节点。
- **多成员扩展与未注册开放唤醒**：支持按表自由扩展家庭 **成员（Member）** 与 **角色（Role：`adult` / `senior` / `child`）**，提供差异化语速、停顿容忍、权限裁剪与个人记忆隔离；同时保证**未注册声音（`Unenrolled`）**只要准确唤醒即可安全使用家庭共享能力，绝不泄露个人隐私记忆。
- **默认拒绝的 Home Assistant 可见性与安全守卫**：`ha-policy.yaml` 统一负责实体暴露（`exposed_domains`、`exposed_entities`、`denied_entities`）与设备控制守卫——默认禁止原始 `lock` / `cover` / `camera` / `alarm_control_panel` / `hassio` / `update` 操作，强制参数不变量，并将敏感动作限定在已批准脚本内，不再依赖 Home Assistant Assist。
- **自然低延迟语音体验**：采用 OpenAI **Responses API**（`/v1/responses`）流式回合引擎，配合静态 KV 缓存友好系统指令、Go `text/template` 家庭上下文与续轮状态增量、流式 TTS、按延迟分级的工具反馈（快速设备/记忆/日程操作静默执行，慢速 MCP 工具附带 `thinking_pulse` 心跳并抑制尾随过渡语），以及零网络传输的 ESP32 Flash 提示音（`thinking`、`thinking_pulse`、`turn_error`、`wake_ack`）与 1 秒 `CLAIMING` 预缓冲。
- **闭环唤醒词与安全固件工作流**：同仓提供通用 Waveshare ESP32-S3 ESPHome 固件包（采用 ESPHome 内置 Noise 加密 OTA、可选零 eFuse RSA-3072 固件签名校验与双分区 `safe_mode` 自动回滚）、可选开启的音频/交互诊断采集器，以及 Recipe 驱动的 `microWakeWord` 训练、验证集校准与物理硬件在环（HIL）评测套件。

---

**唤醒和身份分开判断。** 可选的多头模型负责识别不同发音，不推断成员身份。Hub 可在本地核对唤醒词与命令的说话人，验证后按成员加载上下文，将个人提醒发往本人绑定的手机。追问时换人不能接手上一位的个人指令。参见[配置与验收](docs/DEPLOYMENT.md#member-profiles-and-private-reminders)和[架构决策](docs/adr/0004-wake-evidence-and-personal-delivery.md)。默认镜像不含可选的声纹程序及权重。

`nodelink` 卫星也可在单个标量模型之外[匹配最多 12 组经确认的个人发音](firmware/README.md#personal-wake-matching-optional)（无需第二个神经网络），并可搭配常驻 `--daemon` ONNX 辅助进程实现无冷启动声纹识别及面向候选唤醒或环境媒体播放的二阶段离线 ASR 唤醒校验（`wake_verify`）。模型、模板和编译产物均需私密保存。

## 架构总览

```mermaid
flowchart LR
    Nodes["ESP32-S3 房间节点\n(多房间 / 声学邻近组)"] <-->|"nodelink TLS/mTLS (:8443)\n(回合 / 播报 / 唤醒上传)"| Hub["Go HA Add-on\n(node / identity / memory /\nscheduler / brain / tools / collector)"]
    Bridge["HACS 集成\n(鉴权 WS API + MCP 配置)"] <-->|"hubapi HTTP (:8099)"| Hub
    Hub <-->|"Supervisor 本地 API (<2ms)"| HA["Home Assistant Core\n(设备、房间、传感器、通知)"]
    Hub <--> AI["Responses API LLM\n+ MiMo / 流式语音\n+ 可选 MCP 工具"]
    Hub --- DB[("单文件 SQLite WAL\n/data/family_agent.db")]
```

---

## 单仓四支柱结构

一个公开仓库同时原生兼容 **HAOS Add-on 源**（`repository.yaml`）、**HACS 自定义集成源**（`hacs.json`）、**ESPHome 远程板级包** 以及独立的 **唤醒词训练套件**：

| 支柱 | 目录 | 职责 | 运行位置 |
|---|---|---|---|
| **家庭 Agent 中心** | `family_agent/` | Go Home Assistant Add-on：6 个深模块、声明式 `haguard`、SQLite L0–L3 记忆、定时调度器、Responses API 循环与内嵌 HA Ingress 管理页 | HAOS 预编译多架构容器（~25–45 MB 内存） |
| **HA 集成** | `custom_components/ha_family_agent/` | 零依赖极薄非 Assist 配套集成：鉴权 HA WebSocket 命令（`ws_api.py`）与运行时 MCP 配置 | Home Assistant Core（Python） |
| **节点固件** | `firmware/` | 参数化 ESPHome 板级包（支持 Waveshare ESP32-S3-AUDIO-Board、Home Assistant Voice PE 与 Seeed ReSpeaker XVF3800 + XIAO ESP32-S3）与 C++ 外部组件（`wake_audio_upload`、`proximity_wake`、`wake_heads`） | ESP32-S3（ESPHome） |
| **Linux 卫星端** | `linux_satellite/` | 面向 Linux 主机与已 root 智能音箱（如保留原厂 dm-verity 系统共存的 Sonos Beam Gen2 S31：5 路参考 `libsveafe` AEC/MCWF、chunked WAV `AudioClip` 流式播报/压低/打断、Hub 受限 SSH 自愈拉起）的原生 Go + TFLite Micro `nodelink` 卫星 | Linux（`aarch64` / `amd64`） |
| **唤醒词套件** | `wakeword/` | Recipe 驱动的多人群 TTS 合成、流式 INT8 `microWakeWord` 训练、仅验证集校准与 Fail-closed 物理 HIL 评测/压测平台 | 开发工作站（`uv` Python） |

## 部署模型（开源引擎 + 私有配置）

HAOS Add-on 清单（`family_agent/config.yaml`、`Dockerfile`）与 HACS 集成（`custom_components/ha_family_agent/`）均已就绪。
本仓库保持完全通用、不含任何私有家庭信息。部署到你自己的家时，只需提供声明式配置文件（通过 HAOS Add-on 的 `/data/options.json` 与专属 `addon_config:ro` 配置挂载目录，或在独立私有 `homelab` 仓库中锁定本仓发布版本 tag）：

1. **安装 Add-on**：在 Home Assistant 的「设置 → 加载项 → 仓库」中添加 `https://github.com/jackjinke/ha-family-agent`，安装 **HA Family Agent**（通过与版本匹配的 `image:` 直接拉取 `ghcr.io` 预编译镜像，不在 HAOS 上编译），并填入你的 `hub.yaml`、`nodes.yaml`、`members.yaml`、`ha-policy.yaml` 及可选的 `prompt.tmpl` / `state.tmpl`（参考 [`family_agent/examples/`](./family_agent/examples/)）。
2. **安装 HACS 集成**：在 HACS 中添加同一仓库地址，安装 **HA Family Agent**，完成本地 Add-on 连接（提供鉴权 WS 档案/声纹录入命令与热增删外部 MCP Server）。
3. **配置实体暴露与节点区域**：在 `ha-policy.yaml` 中声明 `exposed_domains` / `exposed_entities`（及可选 `denied_entities`，无需配置 Assist 管线），并在 HA 设备页将 ESPHome 节点分配到对应 **区域（Area）**（Hub 通过 ESPHome 原生 `api:` 实时动态跟随）。
4. **刷入 `nodelink` 节点固件与可选自定义唤醒词**：在 Linux 工作站上使用 `wakeword/` 配合私有 `recipe.yaml` 完成自定义唤醒词训练、校准与物理 HIL 验证（所有真实录音与 `.tflite` 模型权重均留在私有目录中），并通过 `firmware/`（`hub_*` 替换项）部署多节点邻近唤醒、支持相对音量衰减的主动播报、固件 Flash 内置提示音与 Noise 加密 OTA。


完整的从零部署步骤与中性占位符替换清单见 [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md)。
---

## 文档导航

- [`docs/DEPLOYMENT.md`](./docs/DEPLOYMENT.md) — 从零到上线的完整部署手册（PKI、Add-on、HACS 与 MCP 热配置、HA 区域联动、ESPHome Flash 提示音与加密 OTA）及中性占位符替换表。
- [`DESIGN.md`](./DESIGN.md) — 完整工程架构设计：6 个深模块与 Go 接口、4 个真实接缝、SQLite WAL+FTS5 表结构、多节点邻近唤醒仲裁、Responses API 与过渡语状态机、声明式 `haguard` 守卫引擎、采集器规范与分期路线图。
- [`GLOSSARY.md`](./GLOSSARY.md) — 统一领域词汇表（供人类与 Agent 在代码、数据表和文档中保持一致命名）。
- [`AGENTS.md`](./AGENTS.md) — 面向 Coding Agent 的精简常驻架构不变量、文档同步规范与校验门槛。
- [`docs/adr/`](./docs/adr/) — 关键架构决策记录（Go Add-on 分层、单仓四支柱打包、无状态 Responses API）。
- [`family_agent/examples/`](./family_agent/examples/) — 多房间、三代同堂家庭场景的中性配置示例，可直接复制改写。

---

## 仓库自检

在仓库根目录执行完整验证门槛：

```sh
uv run --with pyyaml ./scripts/check-public-hygiene.sh
(cd family_agent && go vet ./... && go test -race ./...)
(cd linux_satellite && go vet ./... && go test -race ./...)
uv run --with pytest --with aiohttp --with pyyaml pytest -v custom_components/ha_family_agent/tests/
(cd wakeword && PYTHONPATH=src uv run --with pytest --with pyyaml pytest -v tests/)
```

---

## 开源协议

基于 [Apache License 2.0](./LICENSE) 开源。
