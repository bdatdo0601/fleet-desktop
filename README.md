# fleet-desktop

Isolated Linux desktop computer-use plugin for [Fleet](https://github.com/bdatdo0601/fleet).

It pairs a pure-Go Fleet plugin runtime (`fleet-desktop`) with a minimal Debian 12 ARM64 VM managed by **Lima (`vz`)** on macOS (or a standalone Linux machine tagged `desktop-worker`). The agent interacts with sites that lack an MCP server (Resy, OpenTable, utility/billing portals, unsubscribe batches) through AT-SPI2 Homerow targeting and X11 `XTest`, keeping personal Macs, vaults, and 1Password tokens outside the VM.

## Architecture Summary

- **Plugin runtime (`fleet-desktop`):** Loopback HTTP service (`127.0.0.1:18440`) exposing `/healthz`, Streamable HTTP MCP (`/mcp`), admin-only Edge UI (`https://desktop.<mesh-domain>`), lease endpoints, and config reload.
- **Linux desktop VM (Lima `vz`):** Minimal Debian 12 ARM64 with `Xvnc` (`:1`, `127.0.0.1:5901`), auto-maximized Openbox, `tint2`, `at-spi2-core`, native `chromium` + `firefox-esr`, zero host mounts, and a separate persistent disk mounted at `/var/lib/fleet-desktop/profiles`.
- **Worker daemon (`desktop-worker`):** Pure-Go Linux daemon connecting outbound to the plugin over a multiplexed WebSocket (JSON control envelopes + 13-byte binary frames for JPEG captures and RFB VNC).
- **4-tier auth ladder:** Persistent profile cookies -> origin-bound 1Password blind-fill (`FleetDesktop` vault via optional `OP_DESKTOP_SERVICE_ACCOUNT_TOKEN`) -> `#chat` 6-digit OTP card -> embedded noVNC as last resort.
- **Policy & auto grants:** Default mode is `read_only` with `commit_gate: ask`. Explicit user-initiated per-site and timed `auto` grants (`ttl_15m`, `ttl_30m`, `ttl_2h`, `topic`, `session`, or owner config allowlist) are supported while enforcing user-only activation and a hard destructive floor (`delete_account`, `shell_pipe`).

See [`docs/design.md`](docs/design.md) for the full design specification.

## Install into Fleet

1. Install Lima on the lighthouse Mac (optional when targeting a standalone Linux host):
   ```sh
   brew install lima
   ```
2. Install the plugin from GitHub releases (after tagging a `v*` release):
   ```sh
   fleet plugin install github:bdatdo0601/fleet-desktop
   ```
3. Configure optional 1Password secrets in `FleetAgent` item `plugin-fleet-desktop`:
   - `worker_token` (auto-generated `hex32`): shared bearer token for `desktop-worker`.
   - `op_desktop_service_account_token` (optional): 1Password Service Account token scoped strictly to the `FleetDesktop` vault.

## Provision the Lima Debian VM

```sh
WORKER_TOKEN=<token> ./scripts/lima-setup.sh
```

By default, Lima reverse-forwards `127.0.0.1:18440` inside the VM to `127.0.0.1:18440` on macOS so `fleet-desktop` stays bound strictly to loopback. Override `PLUGIN_WS_URL` (e.g., `wss://desktop-hub.example/ws/worker`) for standalone Linux hosts.

The script creates the persistent `fleet-desktop-profiles` disk (if missing), starts the `fleet-desktop` Lima instance (`vm/lima/fleet-desktop.yaml`), cross-compiles and installs `desktop-worker`, writes `/etc/fleet-desktop/worker.env` (`0600`), and restarts the `systemd` units.

## Local Development

```sh
make vet
make test
make build
make package
shellcheck scripts/lima-setup.sh
```

## Status

Phases 1–4 are implemented end-to-end (`v0.1.0`):
- **Phase 1 (VM & noVNC):** Lima `vz` Debian 12 ARM64 config (`mounts: []`, persistent `fleet-desktop-profiles` disk, reverse loopback forward `127.0.0.1:18440`), `systemd` units, RFC 6455 WebSocket layer (`internal/ws`), authenticated worker hub (`internal/hub`), outbound `desktop-worker` daemon (`internal/worker`), and vendored embedded **noVNC 1.7.0** with RFB human-input takeover.
- **Phase 2 (AT-SPI2 Homerow & XTest):** Embedded `atspi_dump.py` (reads `toolbar_url` strictly outside `ROLE_DOCUMENT_WEB`, never reads password values), reading-order `HomerowMap` compiler with `3×3` 20%-overlap grid cells, `scrot` JPEG capture + binary frame correlation, and stdin-safe `xdotool` (`XTest`) executor with pre-step liveness checks.
- **Phase 3 (Staged Brain, Jev & Audit):** Pure-Go OpenRouter client (`internal/llm`), bounded line action parser + hard destructive floor (`internal/brain`), short-circuit gate (`<= 30` named elements), parallel coarse vision, cropped 5×7 bitmap-pill visual fallback (`RenderCroppedBadges`), per-site/timed `commit_gate` auto grants, loop breaker, and redacted audit persistence (`internal/audit`).
- **Phase 4 (4-Tier Auth Ladder):** Host-only 1Password blind-fill + TOTP (`internal/auth`, `OP_DESKTOP_SERVICE_ACCOUNT_TOKEN` scoped to `FleetDesktop`), origin & role checks on both host and worker, `paused_otp` resume without logging codes, and embedded noVNC as last resort.

Next milestone: Phase 5 (`(role, label)` routine caching and standalone `managed` Linux node provisioning guide).
