<p align="center">
  <img src="assets/icon.jpg" alt="chantune icon" width="160">
</p>

# chantune

Discord bot that plays your Navidrome music in voice channels. Single Go binary, no ffmpeg needed on the bot side.

<img src="https://skillicons.dev/icons?i=go" />

## Setup

1. Create a bot on the [Discord developer portal](https://discord.com/developers/applications). Turn **Public Bot off** (otherwise anyone can invite it and play your library) and **Message Content Intent on** (required to connect).
2. Invite it with the `bot` and `applications.commands` scopes, and these permissions: View Channels, Send Messages, Read Message History, Embed Links, Attach Files, Connect, Speak.
3. Use a non-admin Navidrome account with the default `opus` transcoding. The bot only sees public playlists and its own.
4. Set `DISCORD_TOKEN`, `NAVIDROME_URL`, `NAVIDROME_USER` and `NAVIDROME_PASSWORD`, then run:

```sh
go build -o chantune . && ./chantune
```

## Usage

Type `;help` or `/help` for the commands. The bot leaves after 3 minutes without music.

## AI disclosure

AI tools such as Claude were used to help build this project.
