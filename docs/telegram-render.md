# Telegram Bot on Render

This repository keeps the original PhoneInfoga CLI and adds a restricted Telegram interface.

## Render deployment

1. In Render, choose **New + → Blueprint** and connect this repository.
2. Render reads `render.yaml` and creates the `phoneinfoga-telegram` Docker web service.
3. Set the two secret environment variables in the service:
   - `TELEGRAM_BOT_TOKEN`: token created with Telegram's official BotFather.
   - `TELEGRAM_ALLOWED_USER_ID`: your numeric Telegram account user ID. Do not use a group ID.
4. Deploy the service and wait for the health check to pass.
5. Open the bot in Telegram and send `/start`, then `/scan +14155552671` using a number you are authorized to assess.

The container starts the existing `phoneinfoga bot` command. The bot polls Telegram and exposes `/health` for Render monitoring. The original CLI remains available in the image.

## Security and operations

- Never commit the bot token or put it in source code.
- Only the configured Telegram user ID can use the bot.
- Use the bot only for lawful checks of numbers you are authorized to assess.
- The service uses a paid always-on web-service plan because a sleeping free instance cannot reliably poll Telegram continuously.
