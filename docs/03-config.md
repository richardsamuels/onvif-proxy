# 03 · Configuration File Format

**English** | [简体中文](03-config.zh-CN.md)

The configuration file is YAML, with a default path of `./config.yaml` (overridable via the `-config` flag or the `CONFIG` environment variable). It is created and rewritten with owner-only permissions (`0600`) because it can contain RTSP and Web passwords. Edits made through the Web UI are validated and then **atomically written back** to the same file; auto-generated persistent fields (uuid, mac) are also written back. A small set of global fields support runtime overrides via environment variables (see Section 3), which makes it easy to change config in Docker deployments without mounting a file.

Hot reload applies device settings plus `server.advertise_ip`, `server.discovery`, the `alarm` section, and Web credentials live (a reload resets every device's motion state to inactive). Changing `web.enabled` or `web.port` through the API requires a process restart, so such an API update is rejected without writing the file. Startup-time environment overrides remain supported for all listed fields, including `ONVIF_WEB_ENABLED` and `ONVIF_WEB_PORT`.

## 1. Full example

```yaml
# Global
server:
  # The local IP advertised to clients. If left empty, it is auto-detected
  # (using the default route's outbound address).
  # In Docker bridge mode this must be set explicitly to the host IP; in macvlan mode, to the container's own IP.
  advertise_ip: ""
  # WS-Discovery switch (turn off if you only want to add devices manually in some environments)
  discovery: true

web:
  enabled: true
  port: 8080
  # HTTP Basic auth for the Web UI; leave empty to disable
  username: ""
  password: ""

# TVT / ENS XML alarm-server receiver (see doc 08). The whole block can be omitted (= disabled).
alarm:
  enabled: false
  port: 8899                     # The NVR POSTs /SendAlarmStatus here; motionAlarm id N -> devices[N-1]
  hold_seconds: 60               # Clear a channel not re-reported active for this long; 0 = never
  # Poll the NVR's GetAlarmStatus instead of receiving pushes (port is then not bound).
  # poll:
  #   url: http://10.0.1.57:81     # NVR HTTP API base URL (http/https)
  #   username: admin              # HTTP Basic auth; omit both for none
  #   password: ""
  #   interval_ms: 1000            # default 1000; minimum 100

# Virtual device list — each entry = one ONVIF camera
devices:
  - name: "Garage Camera"           # Required; used for the ONVIF name scope and UI display
    # ---- The following three fields are auto-generated and written back when left empty, keeping device identity stable ----
    uuid: ""                     # RFC 4122 v4
    mac: ""                      # Locally administered address (x2-xx-xx-xx-xx-xx)
    serial: ""                   # SerialNumber; defaults to the first 8 characters of the uuid

    ports:
      soap: 8081                 # ONVIF SOAP/HTTP port (includes the snapshot endpoint)
      rtsp: 8554                 # RTSP passthrough proxy port

    info:                        # GetDeviceInformation fields, all optional
      manufacturer: "OnvifProxy"
      model: "VirtualCam"
      firmware: "1.0.0"

    auth:                        # ONVIF WSSE auth; the whole block can be omitted (omitted = no auth required)
      username: "admin"
      password: "secret"

    # Stream list → one ONVIF Profile per stream (unlimited count, at least 1 required).
    # The first entry is the primary stream: the VideoSource resolution and default snapshot source are taken from it.
    streams:
      - name: main               # profile token = profile_main; unique within the device
        rtsp: "rtsp://user:pass@192.168.1.50:554/h264/ch1/main/av_stream"
        codec: h264              # h264 (default), jpeg/MJPEG, or mpeg4
        width: 2560
        height: 1440
        framerate: 25
        bitrate: 4096            # kbps, used only for capability advertisement
      - name: sub
        rtsp: "rtsp://user:pass@192.168.1.50:554/h264/ch1/sub/av_stream"
        codec: h264
        width: 640
        height: 360
        framerate: 15
        bitrate: 512
      - name: mobile             # A third, fourth entry, etc. can be added freely
        rtsp: "rtsp://user:pass@192.168.1.50:554/h264/ch1/mobile/av_stream"
        codec: h264
        width: 352
        height: 288
        framerate: 10
        bitrate: 128

    snapshot:
      # Optional. If the real camera has its own HTTP snapshot endpoint, fill in its URL here and the proxy will
      # forward it directly (passthrough mode); if left empty, ffmpeg grabs a frame from the stream
      # (defaults to the first stream; can be specified via `stream`).
      url: ""
      stream: ""                 # Which stream ffmpeg should grab a frame from; defaults to streams[0] (the primary stream has the highest resolution but grabbing is slightly slower; specifying sub is faster)
      cache_seconds: 10

  - name: "Front Door NVR Channel 3"
    ports: { soap: 8082, rtsp: 8555 }
    streams:
      - name: main
        rtsp: "rtsp://admin:pw@192.168.1.60:554/cam/realmonitor?channel=3&subtype=0"
        codec: h264
        width: 1920
        height: 1080
        framerate: 20
        bitrate: 2048
```

## 2. Field reference and validation rules

### server

| Field | Type | Default | Description |
|------|------|------|------|
| `advertise_ip` | string | auto-detected | A valid IPv4 address written into XAddrs / StreamUri / SnapshotUri. **URIs inside HTTP responses preferentially use the request's Host header** (NAT-friendly); this field is mainly used for WS-Discovery |
| `discovery` | bool | true | Whether to start UDP 3702 |

### alarm

| Field | Type | Default | Description |
|------|------|------|------|
| `enabled` | bool | false | Start the alarm integration: the `SendAlarmStatus` push receiver, or the `GetAlarmStatus` poller when `poll` is set (see [08-alarm-server.md](08-alarm-server.md)) |
| `port` | int | 8899 | Push receiver TCP port, 1-65535; when enabled in push mode it is included in the global port-conflict check. Unused (not bound, not checked for conflicts) when `poll` is set |
| `hold_seconds` | int | 60 | Safety timeout: a channel not re-reported `true` for this many seconds is cleared. `0` disables the timeout; negative values are rejected |
| `poll.url` | string | — | Required when `poll` is present. The device's HTTP API base URL: `http` or `https` scheme with a host and optional port, no query or fragment (for example `http://10.0.1.57:81`). The proxy POSTs `<url>/GetAlarmStatus` |
| `poll.username` / `poll.password` | string | empty | HTTP Basic credentials; must be set together (both empty = no `Authorization` header) |
| `poll.interval_ms` | int | 1000 | Poll interval in milliseconds; `0` = default; values from 1 to 99 and negative values are rejected |

Channel mapping: `motionAlarm id="N"` drives `devices[N-1]`, so device order in the list matters. Ids beyond the list are logged once and ignored.

### devices[]

| Field | Required | Validation |
|------|:---:|------|
| `name` | ✅ | Non-empty; URL-encoded when entering the scope |
| `uuid` / `mac` / `serial` | — | Generated and **written back to the file** if empty; uuid must be a valid UUID, mac must be a 6-byte MAC-48 address |
| `repacketize` | `false` | Enable FFmpeg stream copy for all streams on this camera. Clients must use RTSP over TCP. FFmpeg limits RTP packets to 1,200 bytes without transcoding. Streams on one port must either all include credentials or all omit them. Each combination of port, path and query must point to a single source URL, including credentials. The Docker image includes FFmpeg. Standalone installations need `ffmpeg` on PATH. |
| `strip_sei` | `false` | All streams on the camera must use H.264. FFmpeg removes all type 6 NAL units, including captions and vendor metadata. This enables the same FFmpeg relay as `repacketize` and uses the same process when both are enabled. The RTSP URI stays unchanged. |
| `ports.soap` / `ports.rtsp` | ✅ | 1-65535; **no conflicts across all devices plus the web port** (validation failure rejects load/save) |
| `streams[]` | ✅ | At least 1 entry; each → one ONVIF Profile. `name` must be unique within the device (lowercase letters/digits/underscore, used in tokens: `profile_<name>` / `vec_<name>`); the first entry is the primary stream |
| `streams[].rtsp` | ✅ | Must use the `rtsp://` scheme; may include userinfo; host and path are parsed for use as the proxy target and StreamUri path |
| `streams[].codec` | — | `h264` (default), `jpeg` (including MJPEG sources), or `mpeg4`; drives the ONVIF `Encoding`, codec-specific configuration node, options, and guaranteed-instance counts. H.265/HEVC is rejected because Profile S has no H.265 encoding |
| `streams[].width/height/framerate/bitrate` | ✅ | Positive integers; used only for ONVIF capability advertisement, does not affect the actual stream |
| `streams[].proxy_port` | — | **Required** when this stream's upstream host:port differs from the primary stream. All streams on the same non-primary upstream must reuse the same value; one port cannot point to different upstreams. Omit it for streams on the primary upstream, which share `ports.rtsp` |
| `auth` | — | If provided, both username and password must be non-empty. **This is a layer independent from RTSP credentials**: `auth` protects SOAP with WSSE and the snapshot HTTP endpoint with Basic auth. Omitting it = no auth required (recommended); if configured, it's suggested to match the camera's RTSP credentials (Unifi Protect only accepts one set of credentials and uses it for both layers). HTTP Basic does not encrypt credentials, so expose the snapshot endpoint only on a trusted network or through TLS |
| `snapshot.url` | — | If set, uses passthrough mode; must be an absolute `http(s)://` URL with a host |
| `snapshot.stream` | — | The stream name used for frame grabbing in ffmpeg mode; defaults to `streams[0].name` |
| `snapshot.cache_seconds` | — | Snapshot cache duration; `0` uses the 10-second default and negative values are rejected |

### RTSP URL breakdown logic

`rtsp://user:pass@host:port/path?query` is split into:

- **Proxy target**: `host:port` (the peer for TCP passthrough);
- `GetStreamUri` returns `rtsp://<advertise>:<proxy port>/path?query` without the username or password. By default the camera authenticates clients. Changing `repacketize` preserves this URI.
- With either FFmpeg option enabled and no login in the source URL, each viewer authenticates directly with the camera. The first interleaved H.264 video packet starts a private FFmpeg process for that connection. Other tracks pass through unchanged. The relay advertises packetization mode 1 to readers when the camera omits the mode or advertises mode 0. This allows FFmpeg to split large frames across packets. With `strip_sei` enabled, the relay rejects UDP and unsupported or ambiguous video descriptions. Check the proxy logs for the listener port, video channel and filter setting when playback starts.
- If the URL includes a login, the proxy checks readers against it and FFmpeg shares one upstream connection per active source.
- **Proxy port allocation for multiple streams**: streams sharing the same `host:port` as the primary stream share `ports.rtsp`; streams with another common upstream explicitly reuse one `proxy_port` (one listening port per distinct upstream). A port cannot be assigned to two upstreams, and the validator also checks global conflicts across soap/rtsp/proxy/web ports.

The YAML parser accepts exactly one document. Null device/stream entries, unknown fields, extra `---` documents, and trailing YAML content are rejected.

### Port planning suggestions

| Purpose | Suggested range |
|------|----------|
| web | 8080 |
| device soap | 8081, 8082, … |
| device rtsp | 8554, 8555, … |
| alarm receiver | 8899 |

## 3. Environment variable overrides

Aimed at Docker/compose scenarios: global fields in the `server`, `web`, and `alarm` sections can be overridden via environment variables, avoiding the need to pre-write sensitive information into a mounted volume.

| Environment variable | Overridden field | Value |
|------|------|------|
| `CONFIG` | Config file path (equivalent to the `-config` flag) | Path |
| `ONVIF_ADVERTISE_IP` | `server.advertise_ip` | IP string |
| `ONVIF_DISCOVERY` | `server.discovery` | `true` / `false` |
| `ONVIF_WEB_ENABLED` | `web.enabled` | `true` / `false` |
| `ONVIF_WEB_PORT` | `web.port` | 1-65535 |
| `ONVIF_WEB_USERNAME` | `web.username` | String |
| `ONVIF_WEB_PASSWORD` | `web.password` | String |
| `ONVIF_ALARM_ENABLED` | `alarm.enabled` | `true` / `false` |
| `ONVIF_ALARM_PORT` | `alarm.port` | 1-65535 |
| `ONVIF_ALARM_POLL_PASSWORD` | `alarm.poll.password` (ignored unless `alarm.poll` is configured in yaml) | String |

Semantics:

- **Precedence: env > yaml**; overrides take effect only in the process's memory and are **never written back** to config.yaml — device add/edit/delete and whole-config saves from the Web UI all start from the original file contents, so env values never get baked into the mounted config file;
- Unset or an empty string = no override (falls back to the yaml value / default);
- After overriding, full validation is re-run (global port conflict check, username/password must be provided as a pair); an invalid value or validation failure causes **startup to fail**, with the reason printed;
- The condition for enabling Basic auth is unchanged: it's enabled only if the effective `username` is non-empty. So if yaml has an empty username and only `ONVIF_WEB_PASSWORD` is set, validation will fail due to the pairing constraint — `ONVIF_WEB_USERNAME` must be set at the same time;
- The device list (`devices`) does not support env overrides — configure per-device settings via the mounted config.yaml or the Web UI.

## 4. Ways to generate a configuration

1. **Zero-config startup (implemented)**: if the config file doesn't exist, a default configuration is auto-generated (web enabled, devices empty), and devices are then added via the Web UI;
2. **Web UI (implemented)**: "➕ Add Device" form → fill in the primary/sub-stream RTSP URLs → click "Probe" to test connectivity first, then auto-fill codec/resolution/framerate → fill in the name and ports (defaults suggest the next free port pair), optional ONVIF auth → "Add" merges into the YAML via `POST /api/devices` and hot-reloads; the device card's "Delete" button removes it via `DELETE /api/devices/{uuid}`;
3. Hand-write the YAML (copy from `config.example.yaml`).
