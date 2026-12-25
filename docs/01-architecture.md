# 01 · Architecture

**English** | [简体中文](01-architecture.zh-CN.md)

## 1. Design Goals

1. **Spec-first**: strictly implement the ONVIF Core Spec / Media Service Spec / SOAP 1.2 / WS-Discovery; every response (including errors) is a well-formed SOAP message — no "unimplemented method → bare HTTP 500".
2. **Zero transcoding**. The default TCP proxy relays bytes directly. With `repacketize` enabled, FFmpeg copies encoded media into new RTP packets.
3. **Single binary**: the Go build output is self-contained (Web UI static assets are baked into the binary via `go:embed`); the Docker image only needs to add ffmpeg on top.
4. **Config is the source of truth**: the YAML config file is the only persisted state; Web UI edits are ultimately flushed to the same YAML, surviving restarts without loss.

## 2. In-Process Components

```
                                ┌────────────────────────────────────────────┐
                                │            onvif-proxy (single process)     │
                                │                                            │
 ONVIF client                   │  ┌──────────────┐      ┌────────────────┐  │
 (Unifi Protect…)               │  │ WS-Discovery │      │  Config Store  │  │
    │  UDP 3702 multicast       │  │  UDP 3702    │      │  (YAML read/    │  │
    ├───────────────────────────┼─▶│  Hello/Bye/  │      │   write, valid- │  │
    │                           │  │  ProbeMatch  │      │   ation, hot    │  │
    │                           │  └──────────────┘      │   reload)       │  │
    │                           │                        └───────┬────────┘  │
    │  HTTP POST /onvif/*       │  ┌──────────────────────────┐  │           │
    ├───────────────────────────┼─▶│ Virtual Device × N       │◀─┘           │
    │                           │  │ ┌──────────────────────┐ │              │
    │                           │  │ │ SOAP HTTP Server     │ │              │
    │                           │  │ │  - Device Service    │ │              │
    │                           │  │ │  - Media Service     │ │              │
    │                           │  │ │  - Event Service     │ │              │
    │                           │  │ │  - /snapshot (JPEG)  │ │              │
    │  RTSP (TCP)               │  │ └──────────────────────┘ │              │
    ├───────────────────────────┼─▶│ ┌──────────────────────┐ │  TCP pass-   │    ┌──────────┐
    │                           │  │ │ RTSP TCP Proxy       │─┼─through──────┼───▶│ Real     │
    │                           │  │ └──────────────────────┘ │              │    │ camera   │
    │                           │  └──────────────────────────┘              │    │ RTSP src │
 Browser                        │  ┌──────────────────────────┐              │    └──────────┘
    │  HTTP :8080               │  │ Web Server               │              │         ▲
    └───────────────────────────┼─▶│  - REST API              │              │         │
                                │  │  - Embedded static UI     │              │         │
                                │  │    (embed)                │              │         │
                                │  │  - /mcp (12 MCP tools)    │              │         │
                                │  │  - RTSP Probe client      │─────────────┼─────────┤ RTSP DESCRIBE
                                │  │  - ffmpeg snapshot/MJPEG  │─────────────┼─────────┘ pull stream
                                │  │    preview                │              │
                                │  └──────────────────────────┘              │
                                └────────────────────────────────────────────┘
```

### Component Responsibilities

| Component | Responsibility |
|------|------|
| **Config Store** | Loads/validates/atomically writes back YAML; generates persisted default values for missing fields (UUID, MAC); publishes reload events to the Manager; after loading, applies `ApplyEnvOverrides` (`ONVIF_*` environment variable runtime overrides, in-memory only, never written back to YAML — see `internal/config/env.go`, docs/03-config.md §3) |
| **Device Manager** | Instantiates N Virtual Device instances from config; handles start/stop and hot reload (stop-then-start, port rebinding) |
| **Virtual Device** | One virtual ONVIF camera = one SOAP HTTP port + one RTSP proxy port; holds this device's profile/encoding parameters/target RTSP address |
| **SOAP layer** | Parses the SOAP Envelope (method name, WSSE header, parameters), routes to a handler, renders the XML response template; unified Fault generation |
| **WS-Discovery** | A single UDP listener answers on behalf of all virtual devices; implements Hello/Bye/Probe→ProbeMatches |
| **Event Service** | Per-device ONVIF PullPoint events (`/onvif/event_service`); holds the device's motion state and per-subscription queues |
| **Alarm Receiver** | Optional HTTP listener (`alarm.port`) for TVT/ENS `SendAlarmStatus` pushes, or a poller of the device's `GetAlarmStatus` (`alarm.poll`); maps `motionAlarm id=N` to `devices[N-1]` and drives its Event Service — see docs/08-alarm-server.md |
| **RTSP proxy** | By default, `io.Copy` relays traffic in both directions. When viewers supply credentials, the camera authenticates each session and FFmpeg receives its H.264 packets over loopback. |
| **Web Server** | REST API + embedded UI; native RTSP probing (OPTIONS/DESCRIBE + Digest auth); invokes ffmpeg to provide snapshots and MJPEG preview; ONVIF self-test; embeds the `/mcp` endpoint, exposing 12 MCP tools (device CRUD, RTSP probe, snapshot, ONVIF self-test, etc.) — see docs/07-mcp.md for details |

## 3. Key Data Flows

### 3.1 Discovery and Adoption (from Unifi Protect's perspective)

```
Protect ──UDP Probe──▶ WS-Discovery ──ProbeMatches(XAddrs=http://ip:port/onvif/device_service)──▶ Protect
Protect ──GetSystemDateAndTime (unauthenticated, time sync)──▶ Device Service
Protect ──GetCapabilities / GetServices (with WSSE)──▶ Device Service (returns Media XAddr)
Protect ──GetProfiles / GetStreamUri──▶ Media Service (returns rtsp://ip:rtspProxyPort/<path>)
Protect ──RTSP/TCP──▶ RTSP proxy ──▶ camera (default)
Protect ◀──RTSP/TCP── gortsplib ◀── FFmpeg ◀── camera (repacketize)
```

### 3.2 Snapshot

```
Client ──GetSnapshotUri──▶ Media Service (returns http://ip:soapPort/onvif/snapshot?token=<profile>)
Client ──GET /onvif/snapshot──▶ ffmpeg -i <real rtsp> -frames:v 1 ──▶ JPEG
```

Snapshot results are cached in memory with a short TTL (10s by default), to avoid ffmpeg storms caused by client polling.

### 3.3 Config Hot Reload

```
UI save ──PUT /api/config──▶ validation (YAML syntax + port conflicts + field validity)
  ├─ validation fails → 400 + error detail, nothing written to disk
  └─ validation succeeds → Manager.ApplyConfig()
                  ├─ stop old Virtual Devices
                  ├─ pre-bind every candidate SOAP/RTSP listener
                  ├─ bind/start Discovery when enabling it
                  ├─ any failure → restart the previous generation; disk remains unchanged
                  └─ success → publish runtime → fsync + atomic rename config.yaml
                                      → WS-Discovery updates metadata (Bye/Hello)
```

### 3.4 MCP Tool Invocation

```
AI client (e.g. Claude Code) ──POST /mcp (JSON-RPC)──▶ go-sdk (Streamable HTTP, stateless)
  └─ routes to one of 12 tools (list_devices/add_device/probe_rtsp/take_snapshot/run_onvif_selftest, etc.)
       └─ reuses the same backend logic as the REST API (Backend/Config Store) ──▶ result (text/image blocks) ──▶ AI client
```

See docs/07-mcp.md for the detailed tool list, authentication, and error semantics.

### 3.5 Alarm → ONVIF Motion Events

```
NVR ──POST /SendAlarmStatus (motionAlarm id=N)──▶ Alarm Receiver (alarm.port)
NVR ◀──POST /GetAlarmStatus every 1s──────────── Alarm Poller (alarm.poll)
  └─ snapshot diff + hold timeout ──▶ devices[N-1] onvif.Server.SetMotion(active)
       └─ queue "Changed" on every pull point
Client ──CreatePullPointSubscription / PullMessages (long poll)──▶ Event Service
  ◀── tns1:RuleEngine/CellMotionDetector/Motion + tns1:VideoSource/MotionAlarm
```

See docs/08-alarm-server.md and docs/02-onvif-spec.md §6.

## 4. Directory Layout (planned)

```
onvif-proxy/
├── cmd/onvif-proxy/main.go        # entry point: flag parsing, wiring, signal handling
├── internal/
│   ├── config/                    # YAML model, load/validate/atomic write, default value generation (UUID/MAC)
│   │   ├── env.go                 # ApplyEnvOverrides: ONVIF_* environment variable runtime overrides (in-memory only, see docs/03 §3)
│   │   └── env_test.go
│   ├── soap/                      # Envelope parsing, WSSE validation, Fault/response rendering
│   ├── onvif/
│   │   ├── device.go              # Device Service handlers
│   │   ├── media.go               # Media Service handlers
│   │   ├── templates/             # XML response templates (text/template)
│   │   ├── events.go              # Event Service handlers (PullPoint subscriptions, motion events)
│   │   └── server.go              # per-device HTTP server, routing, snapshot endpoint
│   ├── alarm/                     # TVT/ENS SendAlarmStatus receiver (motion state, hold timeout)
│   ├── discovery/                 # WS-Discovery UDP listener and message handling
│   ├── rtspproxy/                 # TCP passthrough and FFmpeg relay
│   ├── rtsp/                      # native RTSP probe client (OPTIONS/DESCRIBE, Digest, SDP parsing)
│   ├── mediautil/                 # ffmpeg snapshot / MJPEG preview wrapper
│   └── web/
│       ├── web.go / devices.go …  # REST API
│       ├── mcp.go                 # /mcp endpoint: registers 12 MCP tools, reuses REST backend logic (see docs/07-mcp.md)
│       ├── mcp_test.go
│       ├── onvif_selftest.go      # ONVIF self-test: calls each method against the local virtual device and compares against the baseline table
│       ├── test.go                # RTSP probe/connectivity test etc. /api/test/* endpoints
│       ├── ui/                     # Preact+TSX source (package.json / tsconfig / src), built with esbuild
│       └── static/                # go:embed target: index.html shell + dist/ (committed build output)
├── docs/                          # this design documentation
├── config.example.yaml
├── Dockerfile
├── compose.yaml
└── README.md
```

## 5. Technology Choices and Rationale

| Decision | Choice | Rationale |
|------|------|------|
| SOAP implementation | **Hand-written XML templates**, no WSDL code generation | ONVIF-WSDL-generated Go code is bulky and hard to control; the upstream project's 500 issue stems precisely from its SOAP library's crude handling of unregistered methods. Hand-written templates can be diffed byte-for-byte against real camera messages, and Fault semantics stay fully under our control |
| XML parsing | standard library `encoding/xml` (token-stream style) | Only needs to extract the first child element name of the Body, a handful of parameters, and the WSSE header — no need for full deserialization |
| Config | `gopkg.in/yaml.v3` | Decode and validate YAML |
| MCP endpoint | `github.com/modelcontextprotocol/go-sdk` | Handles MCP sessions and protocol negotiation for `/mcp` |
| UUID/MAC | self-generated via `crypto/rand` (RFC 4122 v4 / locally administered MAC) | No dependency required; persisted back to YAML after first generation, keeping the device identity stable in the client's eyes |
| Snapshot/preview | external ffmpeg process | Implementing stream pulling/decoding in-house would be too costly; ffmpeg is bundled in the Docker image, and running on the host requires it to be present on PATH |
| RTSP probing | **native implementation** (not via ffmpeg) | The UI's "test connection" needs to precisely distinguish error categories (TCP unreachable / 401 auth failure / 404 wrong path / SDP has no video track); ffmpeg's error output cannot be parsed programmatically |
| Web UI | **Preact + TSX + esbuild**, packaged via `go:embed` | Componentization + TypeScript type safety (device cards/forms/config editor are more maintainable than single-file vanilla JS); the Preact runtime is only ~6KB. The build output (`internal/web/static/dist/{app.js,app.css}`) **is committed to the repository**, baked into the binary via `go:embed all:static`; **zero Node dependency** at runtime/in the Docker image, keeping the single-binary property intact. Source lives in `internal/web/ui/` (`npm run build` bundles via esbuild; CI verifies dist has not drifted) |

## 6. Concurrency and Lifecycle

- Each Virtual Device's HTTP server and RTSP proxy run in their own goroutine; `Manager` uses a `context` tree for unified cancellation.
- Hot reload semantics: **transactional stop-then-start**. Config mutations are serialized; the old generation stops, every candidate SOAP/RTSP port is synchronously pre-bound, and only a fully started candidate is atomically persisted. A bind/start/write failure restores the previous generation and leaves the old file intact. Device status reflects listener failures instead of reporting every configured device as running.
- `server.advertise_ip`, Discovery metadata and the Discovery enable switch reload live. Web credentials reload live through request-time auth lookup; listener-affecting `web.enabled`/`web.port` changes are rejected with a restart-required error instead of pretending to apply.
- Snapshot and preview jobs follow the HTTP request lifetime. Client-authenticated streams run FFmpeg per connection. Sources with configured credentials share FFmpeg until the last reader leaves.
- For client-authenticated streams, each listener reserves one input and output buffer pair per configured stream. Concurrent viewers get independent storage. The listener retains only the original pool capacity after disconnects.
- Each listener can launch four FFmpeg processes immediately and replenishes two starts per second. The proxy allows up to 128 simultaneous remux processes across listeners. Starts can wait up to two seconds before the attempt fails.
- Graceful shutdown: SIGTERM → WS-Discovery sends Bye → all listeners closed → in-flight requests awaited (5s timeout).

## 7. Non-Goals (explicitly out of scope)

- PTZ, audio backchannel, Events/doorbell, ONVIF Profile T/G/M — Profile S live streaming + snapshot already satisfies Unifi Protect adoption requirements.
- Video transcoding. FFmpeg copies the encoded stream when remuxing. The TCP proxy is codec-agnostic, but this Profile S implementation intentionally rejects H.265/HEVC configurations because Profile S has no H.265 encoder type.
- Multi-node/cluster — single process, single config file.
