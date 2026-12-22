# agent-poke

agent-poke sends a tiny real model request (a "check-in") to two AI subscriptions, so that their 5-hour usage windows open before you start working. Check-ins run on a schedule, within optional active hours. It is one Go binary with a one-page UI for logins, settings and run history.

It replaces the cron and expect based agent-poke, whose long-running container idled at about 700 MB.

## How it works

- **OpenAI**: you sign in with a ChatGPT plan through a device code. A check-in is one direct request to `https://chatgpt.com/backend-api/codex/responses`. The window's use and reset time come from the response headers, or from the usage endpoint when the headers are missing.
- **Claude**: a check-in runs the official `claude` CLI once with your prompt, no tools and a single turn. It is authenticated by a token from `claude setup-token`. The window's use and reset time come from the CLI's output.

A check-in counts as `ok` only when the model sent a non-empty answer. Settings, logins and the last 200 runs are kept in `state.json` in the data directory.

## Scheduling

Each provider has its own settings and schedule. The service looks for due providers every 30 seconds.

| Situation | Next check-in |
| --- | --- |
| Success, "Follow reset" on, reset time known | One minute after the reset, if that is at most 5 hours 30 minutes away |
| Success otherwise | After the interval (default 60 minutes) |
| Usage limit reached | One minute after the limit resets, or after the interval when the reset time is unknown |
| Failure | After 15 minutes, or after the interval if that is shorter |

A provider without a stored login is skipped: no run is recorded and no message is sent. It becomes due as soon as you log in. Enabling a disabled provider also makes it due at once. A run interrupted by a shutdown is not recorded and runs again after the restart.

### Active hours

"Active from" and "Active until" limit scheduled check-ins to a daily period, in the process time zone, set by `TZ` (Compose default `Europe/Istanbul`). The start belongs to the period and the end does not. A start later than the end wraps past midnight, for example 20:00 to 04:00. Leave both empty to check in around the clock.

A check-in that would fall outside the period, including one that is due right after a login or after enabling, waits for the next start. "Run now" works at any time; the check-in after it is scheduled inside the period. Changing the hours can postpone a pending check-in but never brings it forward, also when it is waiting for the next start or is overdue. Enabling a disabled provider still makes it due at once, inside the new hours.

A new installation starts with these hours:

| Provider | Active from | Active until |
| --- | --- | --- |
| Claude | 06:00 | 22:00 |
| OpenAI | 07:30 | 23:00 |

A state file from a version without active hours keeps checking in around the clock until you set them.

### Choosing the hours

A nine-hour working day holds at most two resets of a 5-hour window, so you can use three windows in it. Start the first window two to three hours before you begin work: the resets then come two to three hours and seven to eight hours into your day.

End the active period at least five hours before the next day's start. The last window is then over by the time the first check-in of the day runs, so the day starts at the same time again. Your own use or "Run now" at night can still open a window. After "Run now", the next check-in is scheduled from that run. The service does not see other use: the first scheduled check-in still runs at the start time, and if a window is already open then, it reports that window's reset and the next check-in follows it.

## Local setup

Install [mise](https://mise.jdx.dev/), then:

```sh
mise trust
mise install
mise run dev
```

Open <http://127.0.0.1:8080>. State is written to `./data`, which git ignores. Claude check-ins need the `claude` CLI on `PATH`. After a login the service sends real requests on its schedule for as long as it runs.

Other tasks: `mise run build`, `format`, `lint`, `test` and `check`. `AGENTS.md` holds the rules for coding agents.

## Server setup

The server runs the Docker image through `compose.yml`, deployed with Dockhand behind an existing Traefik. The app listens on port 8080 and no host port is published. HTTPS terminates at the Cloudflare Tunnel, which forwards traffic to Traefik's `web` entrypoint.

**The UI has no authentication of its own**, and anyone who can open it can replace the provider credentials. It must only be reachable through the access-controlled tunnel (Cloudflare Zero Trust). Never publish it directly. Create the Access policy for the domain before you set `TRAEFIK_ENABLED=true`.

1. Check that Traefik's Docker provider is running, that the external network `proxy` exists and that Traefik is connected to it. Route the application domain to Traefik's HTTP entrypoint in Cloudflare Tunnel.
2. In Dockhand, select the private repository and the `main` branch as the Git source, and `compose.yml` as the Compose file. Leave the Context directory field empty and enable **Build images on deploy**.
3. Give the stack its own name and set the Compose variables listed below. `.env.example` documents them; it does not set them.
4. Start the first deployment manually, then check the health status and the domain.
5. Optionally, set up a signed GitHub push webhook for the stack. Keep its secret in GitHub and Dockhand only. For Cloudflare Access, use an exception for the exact webhook path and no broad bypass. Keep automatic deployment schedules disabled.

The `data` volume holds the logins, settings and history. Its content is secret. `docker compose down -v` deletes it, and with it both logins.

The Claude CLI version is fixed when the image is built, by the `CLAUDE_VERSION` build argument in `Dockerfile`. The CLI does not update itself.

## Login

**OpenAI**

1. Enable device code login in the ChatGPT security settings.
2. Press "Sign in" in the UI, open the link and enter the code within 15 minutes.

"Sign out" only removes the login from this service. It does not end the session at OpenAI.

**Claude**

1. Run `claude setup-token` on a machine with a browser.
2. Paste the token into the UI and press "Save".

Such a token lasts about one year. The UI shows when it was set.

## Environment variables

Read by the service:

| Variable | Default | Meaning |
| --- | --- | --- |
| `LISTEN_ADDR` | `127.0.0.1:8080` (image: `0.0.0.0:8080`) | Listen address |
| `DATA_DIR` | `./data` (image: `/data`) | Directory of the state file |
| `TELEGRAM_NOTIFY_URL` | empty | Where failure messages go; secret |
| `CLAUDE_BIN` | `claude` | Name or path of the Claude CLI |
| `OPENAI_ORIGINATOR` | `agent-poke` | Client name sent to OpenAI |
| `TZ` | system (Compose: `Europe/Istanbul`) | Time zone of server-side times |

Set for Compose. Only `TELEGRAM_NOTIFY_URL` and `TZ` are passed on to the container:

| Variable | Default | Meaning |
| --- | --- | --- |
| `APP_SLUG` | required | Router name, unique in Traefik: lowercase letters, digits and hyphens |
| `APP_DOMAIN` | required | Full domain name of the UI |
| `TRAEFIK_ENABLED` | `false` | `true` makes Traefik route the domain |
| `TRAEFIK_NETWORK` | `proxy` | External Docker network |
| `TRAEFIK_ENTRYPOINT` | `web` | Traefik HTTP entrypoint |
| `TELEGRAM_NOTIFY_URL` | empty | As above; store it as a secret |
| `TZ` | `Europe/Istanbul` | As above |

## Telegram messages

`TELEGRAM_NOTIFY_URL` is a full Bot API address with the chat id:

```text
https://api.telegram.org/bot<BOT_TOKEN>/sendMessage?chat_id=<CHAT_ID>
```

- One message is sent when a provider starts failing, then one every 6 hours while it keeps failing. After a recovery, the next failure is reported at once.
- A message that could not be delivered is tried again with the next failed run.
- A reached usage limit is not a failure and sends nothing.
- A missing login sends nothing. A login that stops working is reported. An OpenAI login that was rejected is also removed, so the card then shows "login needed" and check-ins stop until you sign in again.
- When the service itself is down, nothing is sent.

## First verification

1. Wait until the Codex 5-hour window is idle, meaning that no window is open.
2. Sign in to OpenAI. The first check-in starts by itself within 30 seconds, or at the next start when it is outside the active hours. To start it yourself, disable the provider before you sign in, then press "Run now", and enable the provider again afterwards.
3. Check on <https://chatgpt.com/settings/usage> or in the Codex CLI that the 5-hour window started.
4. Check that the card shows a reset time about five hours ahead.
5. Do the same for Claude with <https://claude.ai/settings/usage>.

## Cutover from the old agent-poke

Do this once both providers pass on the server. Otherwise check-ins and alerts are sent twice.

1. Run `docker compose down` in the old checkout. Leave out `-v` if you want to keep the old logins.
2. Remove any agent-poke lines from the host's crontab with `crontab -e`.

## Limits and assumptions

- The OpenAI path uses the Codex CLI's login client and backend endpoint. That is not a documented public contract: it can change, or OpenAI can reject it.
- The service can prove that a real request was answered. It cannot prove how the provider accounts for its usage windows.
- The check-in prompt is passed to the `claude` CLI as given, so it should stay a plain short message.
- The Claude CLI output fields that report the window are undocumented. If they change, check-ins still work, but the window shows as unknown and the interval is used.
