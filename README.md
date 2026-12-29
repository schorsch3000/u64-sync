# U64 Sync

U64 Sync is a slow, throttled, read-only mirror of an Ultimate64's SD card over its FTP server.
Never writes to the device.

- **Sync:** a crawler inventories the device (`MLSD`, size + mtime), a copier downloads new and
  changed files atomically (temp file, rename) into `data/current/<SD|Flash>/...`.
- **Deletions:** files that vanish on the device are removed locally after a grace period
  (default 7 days); a mass deletion is refused until approved in the UI.
- **Snapshots (optional):** hardlink trees of the mirror with last/daily/weekly/monthly retention.
- **Verification:** local files are re-hashed against the sha256 stored at download; bad or missing
  copies are downloaded again.
- **Device configuration (optional):** with `device_config.enabled`, the device's own settings are
  read from its REST API and saved as `u64-config.cfg` (loadable on the device, downloadable in the web UI) in the root of the mirror (snapshots
  include it; it is rewritten only when something changed). It can contain network and WiFi
  passwords, so it is written owner-only and the option is off by default.
- **MQTT (optional):** status as retained messages, settings and commands from the broker, see
  [MQTT](#mqtt).
- **Web UI:** dashboard, file browser, file download, folder zip, retry or delete failing files,
  pause device traffic for 5 minutes to 24 hours. Optional basic auth.

## Run

    cp config.example.yaml config.yaml    # set device.host
    go run ./cmd/u64-sync          # reads ./config.yaml; use -config <file> for another one

Docker:

    mkdir -p data                         # bind mount; must be owned by you, not root
    cp config.example.yaml config.yaml
    echo "U64_UID=$(id -u)
    U64_GID=$(id -g)
    U64_WEB_PASSWORD=change-me" > .env
    docker compose up -d

The container runs as `U64_UID:U64_GID` (default 1000:1000) so it can write `./data`. Keep
`current/`, `snapshots/` and `tmp/` below that one directory: atomic rename and hardlinks need a
single filesystem.

Env overrides: `U64_HOST`, `U64_FTP_PASSWORD`, `U64_REST_PASSWORD`, `U64_WEB_USER`,
`U64_WEB_PASSWORD`, `U64_WEB_LISTEN`, `U64_DATA_DIR`.

Windows: unzip the release, edit `config.yaml`, run `u64-sync.exe -config config.yaml`. Device file
names Windows cannot store (`: ? * " < > |`, trailing dot/space, `CON`, `NUL`, ...) and `%` are saved
as `%XX` (e.g. `a?b.prg` becomes `a%3Fb.prg`); the web UI shows the real names. Store the data on
an NTFS volume (snapshots need hardlinks).

`cmd/u64-probe` inspects a device (FTP features, listing format, connection limit).

## MQTT

With `mqtt.enabled` the service connects to a broker and publishes everything below the
configured prefix (`P` below) as **retained** messages. Payloads are plain text, except `P` and
`P/errors`, which are JSON. Names follow the device's REST API: lower case, snake_case. Times are
RFC 3339 UTC. Empty values are not published (an empty retained payload would delete the topic).

| Topic | Content |
|---|---|
| `P` | the whole status as one JSON (includes the device configuration) |
| `P/online` | `true` while the service runs; the broker sets `false` if it dies (last will) |
| `P/active`, `P/paused_until` | `false` and the end of the pause while device traffic is paused |
| `P/service/version` | version of this program |
| `P/device/power`, `P/device/power_changed` | `on`/`off` and when it last changed |
| `P/device/<field>` | `product`, `firmware_version`, `hostname`, `unique_id`, ... from `/v1/info` |
| `P/sync/<field>` | `files`, `bytes`, `backed_up_files`, `backed_up_percent`, `pending`, `pending_bytes`, `failing`, `deleted_remote`, `last_complete_sync`, `last_complete_crawl`, `roots`, `deletion_brake`, `crawler_error`, `copier_error` |
| `P/snapshots/<field>`, `P/verify/<field>` | the snapshot and verification boxes of the dashboard |
| `P/settings/speed_limit_kib`, `P/settings/command_delay_ms` | current throttle settings |
| `P/errors` | JSON list of failing files (at most 100; `P/sync/failing` has the total) |
| `P/config/<category>/<item>` | device configuration; values of items whose name suggests a secret (password, token, key, ...) are `**REDACTED**` |

Input is written to these topics. Each message is consumed once and then deleted from the broker,
retained or not, so it is not replayed on reconnect:

| Topic | Payload |
|---|---|
| `P/set/speed_limit_kib` | integer >= 0 (0 = unlimited) |
| `P/set/command_delay_ms` | integer 0..60000 |
| `P/cmd/pause` | duration from 5 minutes to 24 hours: seconds (`900`), or with suffix `m` or `h`, fractions allowed (`15m`, `0.5h`) |
| `P/cmd/resume`, `P/cmd/crawl`, `P/cmd/snapshot`, `P/cmd/retry_all` | any non-empty payload |

A setting that is invalid (negative, not a number, out of range) is ignored and the last good
value is published again. A valid one is published retained, so it also survives a restart. A pause
never lasts longer than 24 hours. With MQTT, a pause that is still running survives a restart.

At startup the broker wins: settings, `device/power`, `device/power_changed` and a running pause
found as retained messages replace the local ones; local data fills in what the broker lacks and is
all there is without MQTT.

    mosquitto_pub -t u64/set/speed_limit_kib -m 100
    mosquitto_pub -t u64/cmd/pause -m 30m
    mosquitto_sub -v -t 'u64/#'

## Development

`make help` lists all tasks. The common ones: `make build`, `make test`, `make check` (what CI
runs: gofmt, tidy, vet for three platforms, race tests), `make dist` (release archives).
Tests run against an in-process fake Ultimate64 (`internal/fakeftp`), no device needed.

## License

MIT, see [LICENSE](LICENSE). Bundled Blades CSS (a Pico CSS fork) and htmx (both MIT) keep their licenses in `internal/web/static/`.
