# cuboai-rtsp

A lightweight, zero-transcoding **Go** rewrite of [Fredde87/cuboai-tutk](https://github.com/Fredde87/cuboai-tutk) (incorporating protocol and auth improvements from [niruse/cuboai](https://github.com/niruse/cuboai)) that connects directly to CuboAI cameras over LAN TUTK/Kalay UDP and exposes a native **RTSP** stream for **Scrypted**, HomeKit, VLC, or any NVR — designed to run with minimal CPU and memory on a **Raspberry Pi 4**.

## Key Features

- **Zero transcoding, zero native `.so`, zero FFmpeg / go2rtc**: Pure Go single static binary (`CGO_ENABLED=0`). Passes native **H.264** (auto-detects **H.265/HEVC** too) + **AAC-LC 16 kHz mono** straight to RTSP (`gortsplib/v4`).
- **Two-way audio (RTSP ONVIF backchannel)**: Advertises an ONVIF backchannel track (`MPEG4-GENERIC/16000/1`, `a=sendonly`) and streams incoming AAC audio directly to CuboAI's channel-1 speaker protocol (`SPEAKERSTART` → talk grant → paced 64 ms ADTS + SACK resend recovery → `SPEAKERSTOP`).
- **Full LAN reliability stack**:
  - Byte-exact TUTK `TransCodePartial` / `ReverseTransCodePartial`
  - Camera clock echo (`0x0B`) to arm retransmission
  - Selective-repeat SACK missing-list + lone-hole padding (`count >= 2`)
  - Systematic GF(2⁸) Reed-Solomon single-fragment FEC parity reconstruction
  - 8-byte AV header extension parsing & outage resync
  - Smooth 64 ms `AudioTimeline` + shared-base `AVTimeline` with clock-rebase across reconnects (eliminates iOS/HomeKit audio dropouts)
  - Clean-GOP IDR gating & automatic session reconnect without dropping RTSP clients
- **One-shot cloud `login` helper**: Fetches your camera's `uid`, `account`, `password`, and LAN IP via CuboAI's Cognito SRP (+ MFA) API and writes a ready-to-use `config.yaml`. After that, streaming is **100% local LAN** with zero cloud traffic.

## Quick Start on Raspberry Pi 4

### 1. Copy the binary to your Raspberry Pi 4

Pre-built static binaries are in `dist/`:
- **Raspberry Pi OS 64-bit** (`uname -m` = `aarch64`): `dist/cuboai-rtsp-linux-arm64`
- **Raspberry Pi OS 32-bit** (`uname -m` = `armv7l`): `dist/cuboai-rtsp-linux-armv7`

```bash
scp dist/cuboai-rtsp-linux-arm64 pi@<pi-ip>:/tmp/cuboai-rtsp
ssh pi@<pi-ip> 'sudo install -m 0755 /tmp/cuboai-rtsp /usr/local/bin/cuboai-rtsp'
```

### 2. Create `config.yaml`

**Option A — Fetch credentials automatically from CuboAI cloud (one-time):**

```bash
cuboai-rtsp login -out config.yaml
```

Enter your CuboAI email, password, and MFA code (if enabled). Verify `camera_ip` matches your camera's DHCP reservation on your router.

**Option B — Manual static config:**

Copy `config.example.yaml` to `config.yaml` and fill in `uid`, `account`, `password`, and `camera_ip` (or pass `-uid`, `-account`, `-password`, `-camera-ip` / `CUBOAI_*` env vars).

### 3. Run the RTSP server

```bash
cuboai-rtsp serve -config config.yaml -v
```

Your stream is now available at:
```
rtsp://<pi-ip>:8554/<camera-name>
```

### 4. Add to Scrypted

1. In Scrypted, install the **RTSP Camera Plugin** (or **ONVIF / Rebroadcast**).
2. Add a new RTSP camera with URL: `rtsp://<pi-ip>:8554/<camera-name>` (add credentials if you configured `rtsp.username`/`rtsp.password`).
3. Because your CuboAI outputs native **H.264** + **AAC-LC**, Scrypted / HomeKit Secure Video can restream directly with **no video transcoding**.
4. For **Two-Way Audio** in Scrypted:
   - Enable RTSP backchannel (`Two Way Audio` → `RTSP Backchannel` / `ONVIF` backchannel).
   - The server advertises `MPEG4-GENERIC/16000/1` (`AAC-hbr`) when the client includes `Require: www.onvif.org/ver20/backchannel`; Scrypted encodes outgoing mic audio directly to 16 kHz mono AAC-LC and sends it to CuboAI's speaker with zero audio encoding on the Pi.

### 5. Run as a systemd service (or Docker)

```bash
sudo mkdir -p /etc/cuboai-rtsp
sudo install -m 0600 config.yaml /etc/cuboai-rtsp/config.yaml
sudo install -m 0644 cuboai-rtsp.service /etc/systemd/system/cuboai-rtsp.service
sudo systemctl daemon-reload
sudo systemctl enable --now cuboai-rtsp
journalctl -u cuboai-rtsp -f
```

Or with Docker Compose (`network_mode: host`):
```bash
docker compose up -d --build
```

## Building & Testing (via Docker)

```bash
make test             # Run unit + RTSP integration tests with -race
make build-all        # Cross-compile linux/arm64 and linux/armv7 binaries into dist/
```

## License & Acknowledgments

Licensed under the [MIT License](LICENSE).

Protocol reverse-engineering, recovery/FEC mechanics, A/V timeline pacing, and cloud login details are ported from:
- [Fredde87/cuboai-tutk](https://github.com/Fredde87/cuboai-tutk) (MIT)
- [niruse/cuboai](https://github.com/niruse/cuboai) (MIT)

> Independent interoperability software for cameras you own. Not affiliated with CuboAI / Cubo or ThroughTek.

