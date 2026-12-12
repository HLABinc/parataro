# Gateway watchdog

Run the monitor independently of the gateway and mount `$HERMES_HOME` read-only at the configured `HERMES_HOME` path. The image runs as `10000:10000` (Hermes's default UID/GID); if the gateway owner is remapped, set the monitor's Compose `user` to match so it can read the private `.env`.

The heartbeat is the top-level `updated_at` in `gateway_state.json`. In Hermes v0.23.5, [gateway housekeeping](https://github.com/NousResearch/hermes-agent/blob/v0.23.5/gateway/run.py#L4383-L4399) restamps it every 60 seconds even when idle; [the status writer](https://github.com/NousResearch/hermes-agent/blob/v0.23.5/gateway/status.py#L1115-L1118) writes it as UTC and [Hermes uses a 120-second freshness limit](https://github.com/NousResearch/hermes-agent/blob/v0.23.5/gateway/status.py#L1199-L1210). `gateway.pid` is an identity record, not a heartbeat: its PID (and start time, when available) must match the snapshot. The monitor does not signal processes across PID namespaces. A healthy snapshot must also say `gateway_state: running` and `platforms.slack.state: connected`.

The monitor checks at startup and every 60 seconds. Set `PARATARO_OPS_CHANNEL` in the container environment to enable Slack alerts. The monitor reads `SLACK_BOT_TOKEN` from `$HERMES_HOME/.env` and posts an outage message, a reminder after each six hours down, and a recovery message. Delivery failures are retried on subsequent checks; `parataro.stopped` suppresses posting while present. Alert history is in memory, so a monitor restart during an outage can send a new alert.

`monitor once` prints JSON and exits 0 if healthy, 1 otherwise; it never posts to Slack. The stop marker is reported separately and does not change the health result.
