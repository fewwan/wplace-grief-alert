# Wplace Grief Alert

Get alerted on Discord when any of your drawings on [wplace.live](https://wplace.live/) are griefed.

![Example alert](assets/example.png)

# Options

| Flag            | Description                                | Default      | 
|-----------------|--------------------------------------------|--------------|
| `--webhook`     | Discord webhook URL                        | **Required** |
| `--overlays`    | Path to overlay images                     | `./overlays` |
| `--dry-run`     | Do not send alerts                         | `false`      |
| `--interval`    | Recheck interval in minutes (0 = run once) | `0`          |
| `--scale`       | Scale factor for diff images               | `4`          |
| `--attempts`    | Max download attempts per tile             | `4`          |
| `--concurrency` | Max concurrent tile downloads              | `8`          |

# Overlay Format

Overlay files must be named in the following format:

```
NAME_TX_TY_PX_PY.png
```

### Where:

- `NAME`: Overlay name
- `TX`, `TY`: Tile coordinates
- `PX`, `PY`: Pixel coordinates

### Example:

```
drawing1_100_100_100_100.png
```

# Usage

```sh
go run github.com/fewwan/wplace-grief-alert@latest --webhook "https://discord.com/api/webhooks/..."
```

# Docker Usage

```yaml
services:
    wplace-grief-alert:
        image: ghcr.io/fewwan/wplace-grief-alert:latest
        container_name: wplace-grief-alert
        restart: unless-stopped
        environment:
            WEBHOOK: "https://discord.com/api/webhooks/..."
            INTERVAL: "10"
        volumes:
            - ./overlays:/overlays:ro
```

# Notes

- Transparent means it is ignored. Any color is valid.
- Special color with hex code `#DEFACE` means must be transparent.
