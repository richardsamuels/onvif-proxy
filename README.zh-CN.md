# onvif-proxy

[English](README.md) | **简体中文**

[![build-and-push](https://github.com/Aiaid/onvif-proxy/actions/workflows/docker-publish.yml/badge.svg)](https://github.com/Aiaid/onvif-proxy/actions/workflows/docker-publish.yml)

用 Go 编写的 **RTSP → ONVIF 虚拟摄像机代理**。把任意已有的 RTSP 流(IP 摄像头、NVR 通道、树莓派、ffmpeg 推流等)包装成符合 ONVIF Profile S 规范的虚拟设备,供 Unifi Protect、群晖 Surveillance Station、Frigate 等 ONVIF 客户端自动发现和收编。

> **为什么再造一个轮子?** 现有的 [daniela-hase/onvif-server](https://github.com/daniela-hase/onvif-server) 及其 fork [p10tyr/rtsp-to-onvif](https://github.com/p10tyr/rtsp-to-onvif) 基于 Node.js `soap` 库 + WSDL 实现,凡未显式注册的方法都会抛出格式不规范的裸 HTTP 500(实测 `GetCapabilities`、`GetScopes`、`GetNetworkInterfaces` 均会 500),导致部分客户端判定设备不兼容。本项目用 Go 从零重写,完整实现必选方法集与标准 Fault 语义,并内置 Web UI 用于配置和测试。

## 特性

- **ONVIF Profile S 必选方法全覆盖** —— Device 与 Media 服务的必选方法全部实现;未实现的可选方法返回规范的 `ter:ActionNotSupported` SOAP Fault,而非裸 500。
- **每设备多媒体 Profile** —— 不限于高/低两档:可定义任意数量的命名流(`main` / `sub` / `mobile` / …),每条流对应一个独立的 ONVIF Profile、编码配置与流地址。
- **如实声明编码** —— 每个 Profile 在配置、Options 和保证实例计数中一致声明 H.264、JPEG/MJPEG 或 MPEG-4。ONVIF Profile S 没有 H.265 编码器类型,因此会明确拒绝 H.265/HEVC。
- **快照支持** —— `GetSnapshotUri` 开箱即用:真实摄像头自带 HTTP 快照接口则直接透传,没有则由内置 ffmpeg 从 RTSP 流抓取 JPEG 帧(带短 TTL 缓存)。补上了上游项目缺失的能力。
- **WS-Discovery** —— UDP 3702 组播发现,Hello / Bye / ProbeMatches 齐全,客户端可自动发现虚拟设备。
- **TVT / ENS NVR 移动侦测事件** —— 可选的内置报警服务器接收 NVR 推送的 XML `SendAlarmStatus`(NVR 无法推送时也可每秒轮询其 `GetAlarmStatus`),把 `motionAlarm id=N` 转为第 N 台虚拟设备上的 ONVIF PullPoint 移动事件(`tns1:RuleEngine/CellMotionDetector/Motion`、`tns1:VideoSource/MotionAlarm`),见 [docs/08-alarm-server.zh-CN.md](docs/08-alarm-server.zh-CN.md)。
- **零转码 RTSP 代理** —— 默认使用 TCP 透传。可为单台摄像头启用 [`repacketize`](docs/03-config.zh-CN.md)，让 FFmpeg 通过 RTSP/TCP 重新封装音视频流，每个 RTP 包最大 1200 字节。
- **可选 SEI 过滤** —— 在摄像头配置中设置 `strip_sei: true`，FFmpeg 将移除所有 H.264 SEI 元数据（包括字幕），无需转码。默认关闭。
- **Web UI** —— 除 YAML 配置文件外,内嵌小型 Web 后端:在线编辑配置、RTSP 连通性探测(原生 RTSP 客户端,支持 Digest/Basic 认证与 SDP 解析)、抓取快照、MJPEG 实时预览、对虚拟设备本身做 ONVIF 自检。
- **事务式热重载** —— 配置变更会先完成校验和 listener 预留再提交;绑定或落盘失败会恢复旧运行态,旧配置文件保持不变。
- **Docker 优先部署** —— 多阶段构建,镜像内置 ffmpeg;提供 macvlan compose 示例,每台虚拟设备可在局域网拿到独立 IP/MAC。
- **单二进制** —— Go 程序内嵌 Web UI。直接运行时，重新分包、视频预览和 RTSP 快照需要 PATH 中有 `ffmpeg`。
- **内置 MCP 服务端点** —— `/mcp`(Streamable HTTP)把设备增删改查、RTSP 探测、快照、ONVIF 自检等能力以 MCP 工具形式暴露给 Claude Code 等 AI 客户端(见 [docs/07-mcp.zh-CN.md](docs/07-mcp.zh-CN.md))。

## 文档

| 文档 | 内容 |
|------|------|
| [docs/01-architecture.zh-CN.md](docs/01-architecture.zh-CN.md) | 总体架构、模块划分、数据流、目录结构 |
| [docs/02-onvif-spec.zh-CN.md](docs/02-onvif-spec.zh-CN.md) | ONVIF / SOAP / WS-Discovery / WSSE 规范符合性设计、方法矩阵(Device/Media/Events)、Fault 语义 |
| [docs/03-config.zh-CN.md](docs/03-config.zh-CN.md) | YAML 配置格式与校验规则 |
| [docs/04-web-api.zh-CN.md](docs/04-web-api.zh-CN.md) | Web 后端 REST API 与 UI 设计 |
| [docs/05-deployment.zh-CN.md](docs/05-deployment.zh-CN.md) | Docker / macvlan 部署方案 |
| [docs/06-internal-api.zh-CN.md](docs/06-internal-api.zh-CN.md) | 包间导出接口与集成契约 |
| [docs/07-mcp.zh-CN.md](docs/07-mcp.zh-CN.md) | 内置 MCP 服务端点(`/mcp`)、工具清单、实现契约 |
| [docs/08-alarm-server.zh-CN.md](docs/08-alarm-server.zh-CN.md) | TVT / ENS XML 报警服务器接收器及其到 ONVIF 移动事件的映射 |

## 快速开始(Docker)

双架构镜像(`linux/amd64` + `linux/arm64`,内置 ffmpeg/ffprobe)在每次 push 到 `main` 时发布到两个仓库:

| 仓库 | 镜像 |
|------|------|
| GHCR | `ghcr.io/aiaid/onvif-proxy` |
| Docker Hub | `docker.io/anend/onvif-proxy` |

Tag 规则:`latest`(main)、`main`、`sha-<短哈希>`、发版时的 `vX.Y.Z`。

```bash
# Linux host 网络(最简单;组播发现可用)
docker run -d --name onvif-proxy --network host \
  -v onvif-proxy-config:/config \
  ghcr.io/aiaid/onvif-proxy:latest

# 打开 Web UI,用表单添加设备
open http://<host>:8080
```

首次运行**无需准备配置文件** —— 会在 `onvif-proxy-config` volume 中自动生成默认配置,设备完全可以通过 Web UI 添加("➕ 新增设备"表单会探测你的 RTSP URL 并自动回填分辨率/帧率)。镜像以非 root 用户 `10001:10001` 运行,使用 named volume 无需修改宿主机目录权限。host bind mount、备份、macvlan(每个代理独立 IP/MAC)及 bridge 模式(Docker Desktop)见 [docs/05-deployment.zh-CN.md](docs/05-deployment.zh-CN.md) 与 [compose.yaml](compose.yaml)。

默认的 Web UI/MCP listener 没有密码。请仅在可信网络中使用,或在暴露主机前设置 `ONVIF_WEB_USERNAME` 与 `ONVIF_WEB_PASSWORD`。完整配置编辑器在通过认证后仍会显示摄像头凭证,这是设计行为。

全局配置也支持环境变量覆盖(`-e ONVIF_WEB_USERNAME=admin -e ONVIF_WEB_PASSWORD=…` 给 Web UI 配 Basic 认证,另有 `ONVIF_ADVERTISE_IP`、`ONVIF_DISCOVERY`、`ONVIF_WEB_ENABLED`、`ONVIF_WEB_PORT`)。env 优先于 YAML,仅内存生效,绝不写回挂载的配置文件 —— 详见 [docs/03-config.zh-CN.md](docs/03-config.zh-CN.md) 第 3 节。

### Docker env 覆盖示例

`compose.yaml`(仓库自带这份文件,含三种网络模式的注释切换):

```yaml
services:
  onvif-proxy:
    image: ghcr.io/aiaid/onvif-proxy:latest
    network_mode: host          # 或 macvlan / bridge,见 docs/05-deployment.zh-CN.md
    restart: unless-stopped
    volumes:
      - onvif-config:/config
    environment:
      ONVIF_WEB_USERNAME: admin
      ONVIF_WEB_PASSWORD: change-me
      ONVIF_ADVERTISE_IP: "192.168.1.10"   # bridge 模式下必填
      ONVIF_WEB_PORT: "9090"

volumes:
  onvif-config:
```

### config.yaml 示例

最小可用的单设备配置(完整字段说明见 [docs/03-config.zh-CN.md](docs/03-config.zh-CN.md)):

```yaml
server:
  advertise_ip: ""     # 留空 = 自动探测
  discovery: true

web:
  enabled: true
  port: 8080

devices:
  - name: "车库摄像头"
    ports:
      soap: 8081
      rtsp: 8554
    streams:
      - name: main
        rtsp: "rtsp://user:pass@192.168.1.50:554/h264/ch1/main/av_stream"
        codec: h264
        width: 1920
        height: 1080
        framerate: 25
        bitrate: 2048
```

`uuid`、`mac`、`serial` 留空即可,首次保存时自动生成并写回。

## 认证模型(RTSP 与 ONVIF 两层)

存在**互相独立的两层凭证**,这是最容易混淆的点:

| 层 | 配置位置 | 谁来校验 | 作用 |
|----|----------|----------|------|
| RTSP 密码 | `streams[].rtsp` URL 里的 `user:pass@` | 摄像头验证，配置 FFmpeg 登录凭证时代理也会验证 | 拉流认证 |
| ONVIF 密码 | `devices[].auth`(可省略) | **onvif-proxy 本身**(WSSE + HTTP Basic) | 保护 SOAP 与快照 HTTP 接口 |

关键行为:

- `GetStreamUri` 不含用户名和密码。透传时，客户端直接向真实摄像头认证。
- Protect 提供凭证时，源地址中无需填写账号密码。代理转发摄像头的认证质询和客户端的响应。启用 `repacketize` 后，FFmpeg 通过本机回环接收已认证连接的 H.264 视频。
- 若源地址包含凭证，重新分包时 FFmpeg 使用该凭证拉流，代理用它验证每个客户端。
- 切换 `repacketize` 不会改变对外 RTSP 地址。客户端可用缓存的地址重新连接。
- 配置 `devices[].auth` 后,SOAP 使用 WSSE,快照 URL 使用同一组账号密码的 HTTP Basic。Basic 不加密传输,请使用可信局域网或 TLS 终止;
- 不配 `devices[].auth` = ONVIF 与快照接口全放行(仅推荐可信内网)。

**Unifi Protect 提示**:Protect 收编时只让填一组账密,并同时用于两层。请填**真实摄像头的 RTSP 账密**,且 `devices[].auth` 要么不配、要么配成完全相同的一组 —— 千万不要配成不同的。

## 状态

- [x] 设计文档
- [x] 核心实现(SOAP 服务、WS-Discovery、RTSP 代理)
- [x] Web 后端与 UI
- [x] Docker 镜像与 compose
- [ ] Unifi Protect 实机验证

全部包均带单元测试;内置 ONVIF 自检端到端通过(必选方法全部 200,未知方法返回规范的 `ter:ActionNotSupported` Fault)。

## License

[MIT](LICENSE)
