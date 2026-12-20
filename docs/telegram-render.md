# Telegram Bot on Render

This repository keeps the original PhoneInfoga CLI and adds a public Telegram interface with Veiled Eye phone metadata.

## Render deployment

1. In Render, choose **New + → Blueprint** and connect this repository.
2. Render reads `render.yaml` and creates the `phoneinfoga-telegram` Docker web service.
3. Set the required environment variable:
   - `TELEGRAM_BOT_TOKEN`: token created with Telegram's official BotFather. Keep it secret.
4. Deploy the service and wait for the health check to pass.
5. Open the bot in a **private Telegram chat** and send `/start`.

The container starts the existing `phoneinfoga bot` command. The bot polls Telegram and exposes `/health` for Render monitoring. The original PhoneInfoga CLI remains available.

## Commands

- Send a bare international number such as `+967771296378` — automatically runs both PhoneInfoga and Veiled Eye and combines the available technical metadata into one Arabic report. No command prefix is required.
- `/scan +14155552671` — PhoneInfoga-only scan (optional explicit command).\n- `/veiled +967771296378` — Veiled Eye-only technical metadata (optional explicit command).
- `/domain example.com` — passive DNS A/AAAA, MX, NS, TXT lookups and public TLS certificate metadata. Private/local IP destinations are rejected.
- `/help` — show usage.

Veiled Eye 3.1.0 is installed in the same Docker image. The integration invokes the documented CLI form:

```sh
veiled-eye scan --modules phone --no-chain --no-crossref --output report.json +967771296378
```

The phone module's account-registration checks and web-search lookups are disabled with `VEILED_PHONE_IGNORANT=0` and `VEILED_PHONE_WEB=0`. The bot returns only phone-number validity, country/region, carrier, line type and timezone metadata. It does not attempt to identify or locate a person.

## Polling state and health

- The bot uses Telegram long polling and removes an old webhook on startup while preserving pending updates.
- Run exactly one Render instance for this bot token. Telegram does not allow multiple concurrent `getUpdates` pollers for the same token.
- The Blueprint attaches a 1 GB persistent disk at `/var/data`; the polling offset is saved there so completed updates are not normally replayed after a restart.
- `/health` returns HTTP 503 until Telegram polling is working, and again while polling is failing.
- Commands sent in groups are ignored. Replies and scan results are delivered only in private chats.

## Public access and responsible use

- Anyone can start the bot in a private chat; no Telegram user ID allowlist is configured.
- A per-user cooldown is applied to Veiled Eye requests. Public availability can still increase hosting usage, so monitor the Render service.
- Never commit the bot token or put it in source code.
- Use the service only for lawful checks of numbers you own or are authorized to assess.
- Veiled Eye is licensed under GPL-3.0-or-later. See the upstream [Veiled Eye project](https://github.com/emrekybs/veiled-eye).
