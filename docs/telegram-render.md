# Telegram Bot on Render

This repository keeps the original PhoneInfoga CLI and adds a public Telegram interface.

## Render deployment

1. In Render, choose **New + → Blueprint** and connect this repository.
2. Render reads `render.yaml` and creates the `phoneinfoga-telegram` Docker web service.
3. Set the required environment variable:
   - `TELEGRAM_BOT_TOKEN`: token created with Telegram's official BotFather. Keep it secret.
4. Deploy the service and wait for the health check to pass.
5. Open the bot in Telegram and send `/start`. Use `/scan +14155552671` for PhoneInfoga or `/veiled +967771296378` for Veiled Eye.

The container starts the existing `phoneinfoga bot` command. The bot polls Telegram and exposes `/health` for Render monitoring. The original PhoneInfoga CLI remains available. Veiled Eye 3.1.0 is installed in the same image and is invoked by `/veiled`.

## Public access and security

- Anyone who finds the bot can send it commands; no Telegram user ID allowlist is configured.
- Never commit the bot token or put it in source code.
- Public access can lead to high scan volume and increased hosting or third-party service usage. Monitor usage and add rate limits or access controls if needed.
- Use the bot only for lawful checks of numbers you are authorized to assess.
- The service uses a paid always-on web-service plan because a sleeping free instance cannot reliably poll Telegram continuously.


## Veiled Eye integration

- `/veiled +967771296378` runs Veiled Eye's phone module.
- The integration uses `--modules phone --no-chain --no-crossref` so it cannot pivot into other identity modules.
- Phone account-registration checks and web-search lookups are disabled with `VEILED_PHONE_IGNORANT=0` and `VEILED_PHONE_WEB=0`. The bot returns only number-format, validity, country/region, carrier, line-type and timezone metadata.
- Veiled Eye's standalone web UI/server is not started; only the CLI scan is used.
- The package is licensed GPL-3.0-or-later. See the upstream [Veiled Eye project](https://github.com/emrekybs/veiled-eye).
