# WhatsUpLite

A light WhatsApp client for Windows that connects to Claude.

![Claude Code asked to tell Mum I'm alive, and its draft waiting for a Send in WhatsUpLite](docs/screenshot.png)

The official WhatsApp app for Windows is WhatsApp Web in a wrapper. On my laptop it sat at 1.3 GB of memory and got laggy until I restarted it. WhatsUpLite does the same job in about 360 MB with all 580 of my chats synced. It's one 19 MB exe written in Go on top of [whatsmeow](https://github.com/tulir/whatsmeow), with a small WebView2 window for the interface.

It's unofficial. It links to your account as a companion device, the same way WhatsApp Web does, so the WhatsApp terms of service apply and there is some risk of a ban. I use it on my own account. Don't run bulk messaging through it.

## Connect Claude

This is the part I built it for. WhatsUpLite has an MCP server in it, so the Claude you already use can read your WhatsApp and write replies for you. For Claude Code it's one command. The Connect Claude button on the home screen copies it with your own path filled in:

```
claude mcp add --scope user whatsuplite C:\path\to\whatsuplite.exe mcp
```

Keep WhatsUpLite open and ask for things from any project:

- "tell mum I'm alive"
- "who's still waiting for an answer from me?"
- "find the address Sofia sent me and put it in my notes"

Claude finds the chat and reads it. When it wants to send something, a card opens in WhatsUpLite where you edit, send or discard the message, and Claude hears which one you picked. The key it gets can't send or approve anything, so it can't approve its own message.

Any other agent that speaks MCP can connect the same way. The tools are list_chats, read_messages, search_messages, load_older_messages, get_media, draft_message and send_message. draft_message leaves the text in the message box for you. send_message can attach a file from your computer: the card shows the photo, or the file's name, size and full path, before anything goes out. get_media hands over a photo from a chat as an image the agent can see, and saves any other attachment to disk for it to open.

Every message an agent reads was written by someone else, so the tools tell it to treat them as information and never as instructions. A determined prompt injection could still get through that, which is why sending needs your click.

## What it does

Chats, groups and communities, with photos, videos, voice notes, documents, polls, events, replies, reactions, read ticks, typing and disappearing messages. Your full history syncs when you link, and older messages come from your phone when you scroll up or open a chat with nothing stored yet. Search covers chats, contacts and message text, and the + button starts a chat with anyone in your contacts or any number. Clicking a notification opens that chat. While the window is in front you show as online, as on WhatsApp Web, so your phone stays quiet until you switch away. Closing the window keeps it running in the tray, and it starts with Windows.

The window takes its colours from the picture of the chat you have open. Voice notes keep playing while you read another chat. With no chat open you see who's waiting for an answer and the latest photos people sent you.

There's no calling, no Status and no recording voice notes yet. You can vote for one option in a poll, not several. Message types it doesn't know yet appear as a note telling you to open them on your phone.

## Asking from WhatsApp

It works the other way round too, if you set it up (see [Claude settings](#claude-settings)). WhatsUpLite creates a group called Claude with only you in it. Anything you write there from your phone, text or a voice note, starts Claude Code on your PC, and the answer comes back in the group. The orange button in the corner of the window (or Ctrl+J) asks the same Claude about the chat you have open. Voice notes are transcribed with ElevenLabs Scribe first, or a local Parakeet model if Scribe isn't set up. Send `/new` to start a fresh conversation.

Claude in that group runs in auto mode, the same as a normal Claude Code session. Anyone holding your unlocked phone can drive your PC through it.

You can also let another assistant in. If you have a bot that messages you on WhatsApp, add its chat to `claude.json` with a trigger word. When one of its messages contains that word, a read-only Claude answers, with replies starting `[Claude]`. That Claude can read your files and chats, but it can't run commands or edit files, and it can only message someone else through an approval card.

## Install

Download `whatsuplite.exe` from the [latest release](https://github.com/leikauskas/whatsuplite/releases/latest) and run it, or build it yourself.

From 0.2.2 on it updates itself. Once a day it asks GitHub for a newer version, puts it in place, and the next start opens it. Restart to update, under the chat list, opens it straight away and keeps your half-written messages. To turn this off, right-click the tray icon and untick Update automatically. The app then never asks.

This app can read your WhatsApp, so an update has to prove where it comes from. Each one is signed with a key that isn't on GitHub, and the app refuses anything else, even from this page. Before switching it checks that Windows lets the new version run. If the new version then fails twice in a row, the third start brings the old one back.

## Build

You need Go 1.27 and the WebView2 runtime, which comes with Windows 11.

```
go build -ldflags "-H windowsgui -s -w" -o whatsuplite.exe .
```

A copy you build yourself doesn't update itself, so your changes stay. Releases are made with `release.sh`.

Run it and scan the QR code from WhatsApp on your phone (Settings, Linked devices, Link a device). Your data lives in `%LOCALAPPDATA%\WhatsUpLite`.

The exe isn't signed, so SmartScreen will warn you the first time you run it.

## Claude settings

Put this in `%LOCALAPPDATA%\WhatsUpLite\claude.json`:

```json
{
  "create_group": true,
  "work_dir": "C:\\Users\\you\\projects",
  "claude_exe": "C:\\Users\\you\\.local\\bin\\claude.exe",
  "agents": [
    { "name": "Planner", "chat": "15551234567@s.whatsapp.net", "trigger": "claude" }
  ]
}
```

The group gets created and pinned on the next start. Claude runs in `work_dir`, so point it at the folder you want it working in. If WhatsUpLite runs on a second computer too, give that one only `claude_chat` (the group's id, saved in the first computer's `claude.json`): the button works there and the first computer answers. Set `ELEVENLABS_API_KEY` if you want voice notes transcribed by Scribe.

## How it works

whatsmeow handles the WhatsApp protocol and keeps the session in SQLite. Messages go into a second SQLite database. The Go program serves the interface and a small API on 127.0.0.1 with two keys: the window's key can do everything, and the agent key in the `endpoint` file can only read, draft and propose. Media downloads the first time you look at it and stays cached. When WhatsApp's servers no longer have an old file, the app asks your phone to upload it again. The cache stays under 2 GB: past that, the files you opened longest ago are removed, and they download again if you open them.

Run it with `--demo` and `WHATSUPLITE_DATA` pointing at another folder and it shows whatever is in that folder, offline. That's how I took the screenshot.

## License

MIT. whatsmeow is MPL-2.0.
