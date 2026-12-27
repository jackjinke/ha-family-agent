<p align="center"><img src="./custom_components/ha_family_agent/brand/icon@2x.png" width="144" alt="HA Family Agent 图标"></p>

# HA Family Agent

[![License](https://img.shields.io/badge/License-Apache_2.0-blue.svg)](./LICENSE)

[English](./README.md) | 简体中文

**HA Family Agent** 是一套面向 **Home Assistant** 的开源**家庭语音 AI 助手完整方案**：从每个房间的语音节点，到负责对话的 Hub，再到训练自定义唤醒词的工具，都在这个仓库里。

## 特性

- **就近回应**：同一片开放空间可以放多个节点，只有听得最清楚的那个会回应。
- **认得家人**：开启可选的声纹识别后，每位成员有自己的记忆和提醒；访客仍可使用公共功能。
- **默认安全**：门锁、窗帘、摄像头和安防默认禁止操作，助手只能看到和控制你允许的设备。
- **轻量**：一个 Go 程序（内存约 20–45 MB）加一个 SQLite 文件，不需要本地 GPU 和额外的数据库，也不在 Home Assistant OS 上编译。
- **响应快**：对话和语音都是流式的，简单操作直接完成，不说多余的话。
- **自定义唤醒词**：可以自己训练、校准，并在真实硬件上测试。

## 工作方式

```mermaid
flowchart LR
    Nodes["语音节点\n(ESP32-S3 / Linux)"] <--> Hub["Family Agent Hub\n(HA 加载项)"]
    Hub <--> HA["Home Assistant"]
    Integration["HA 集成"] <--> Hub
    Hub <--> AI["大模型 + 语音服务\n+ 可选 MCP 工具"]
```

## 包含什么

| 组件 | 作用 | 运行位置 |
|---|---|---|
| [**Hub**](./family_agent/) | 对话、记忆、日程、设备控制和管理页面 | Home Assistant OS 加载项 |
| [**HA 集成**](./custom_components/ha_family_agent/) | 把已登录的 HA 用户接入 Hub，并管理 MCP 工具 | Home Assistant Core |
| **节点固件**<br>[ESP32-S3](./firmware/esp32/) · [Linux](./firmware/linux/) | 把设备变成语音节点。<br>ESP32-S3：Waveshare ESP32-S3-AUDIO-Board、Home Assistant Voice PE、Seeed ReSpeaker XVF3800<br>Linux：普通主机和已 root 的音箱（如 Sonos Beam Gen2） | ESP32-S3 或 Linux |
| [**唤醒词工具箱**](./wakeword/) | 训练、校准和评测自定义唤醒词 | Linux 工作站 |

## 快速开始

1. **安装加载项**：在 Home Assistant 中添加加载项仓库 `https://github.com/jackjinke/ha-family-agent`，安装 **HA Family Agent**，并填入你的配置（[示例](./family_agent/examples/)）。
2. **安装集成**：在 HACS 中添加同一地址，安装 **HA Family Agent**，并连接到加载项。
3. **设定控制范围**：在 `ha-policy.yaml` 中列出允许的设备，并为每个语音节点分配区域。
4. **配置语音节点**：在 ESP32-S3 或 Linux 设备上安装节点固件。自定义唤醒词可选。

每一步的详细说明见[部署指南](./docs/DEPLOYMENT.md)。家庭配置、录音和训练好的模型请放在私有仓库或目录中。

## 文档

- [部署指南](./docs/DEPLOYMENT.md)：从证书到最终检查的完整流程
- [Hub 配置](./family_agent/DOCS.md)：加载项选项和成员档案
- 节点固件：[ESP32-S3](./firmware/esp32/README.md)、[Linux](./firmware/linux/README.md)
- [唤醒词工具箱](./wakeword/README.md)：训练与评测
- [架构设计](./DESIGN.md)、[决策记录](./docs/adr/)、[词汇表](./GLOSSARY.md)：架构与术语
- [贡献者指南](./AGENTS.md)：项目规则和测试命令

## 许可证

[Apache License 2.0](./LICENSE)
