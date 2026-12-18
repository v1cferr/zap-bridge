# zap-bridge

WhatsApp group bridge that lets an Orca bot read group messages and answer when called.

zap-bridge logs into WhatsApp as a **dedicated bot number** (a WhatsApp Web multi-device
linked device, via [whatsmeow](https://github.com/tulir/whatsmeow)), sits in a few family
groups and:

1. stores every message from the active groups in a local SQLite database;
2. when an allowed person calls the bot, reacts ⏳ to the message and POSTs it to the Orca
   bot's webhook;
3. exposes a localhost-only HTTP API the Orca bot uses to read recent messages and to send its
   answer, which also clears the ⏳;
4. downloads the media (images, documents, videos, audio) of the active groups, transcribes
   audio and extracts video frames, so the bot can answer from them too (see [Media](#media));
5. optionally serves the owner's private chat with the bot, listed in `dm_targets`, the same
   way: stored as context, called with the prefix (see [Direct messages](#direct-messages)).

```text
WhatsApp group ──► zap-bridge ──(webhook POST)──► Orca bot
                      ▲                              │
                      └──── POST /send (localhost) ◄─┘
```

## When the bot is called

A message calls the bot only if all three checks pass, **in this order**:

1. **Active group**: the group is served under the `group_policy` (see
   [Which groups are active](#which-groups-are-active)), or a private chat listed in
   `dm_targets` (see [Direct messages](#direct-messages)). Anything else (other groups, other
   direct messages) is not stored.
2. **Allowed sender**: the author is in `allowed_senders`, by phone JID or LID. Messages from
   other members are stored (as context) but never trigger. Under
   `sender_policy = "members"` this step lets every member through (see
   [Members and the monthly quota](#members-and-the-monthly-quota)). In an
   [owner-member group](#owner-member-groups) only the owner passes, whatever the lists say.
3. **Trigger**: one of
   - the text starts with the prefix (default `/zap`): case-insensitive, leading spaces and
     newlines are ignored, and the prefix must end at a word boundary (`/zapper` does not
     count);
   - the message @mentions the bot (its phone JID or its LID);
   - the message is a reply (quote) to one of the bot's own messages, unless
     `reply_trigger = false`. With it off, a reply to the bot calls it only when the reply
     itself starts with the prefix or mentions the bot.

A mention or a reply only satisfies step 3. It never lets a sender who is not on the list
through. The bot's own messages never trigger.

### Direct messages

A private chat with the bot is served only when its JID (phone JID or LID) is in
`dm_targets`; every other direct message is ignored and not stored, exactly as before. In a
listed chat:

- **Everything is stored**, in both directions: what the person writes, what the bot's
  account sends from another device, and the bot's own `POST /send` messages (reminders
  included). `GET /messages?chat=<dm jid>` then returns the conversation as context.
- **One chat per person.** Messages are stored under the phone JID whenever it is known (as
  the chat, as the alternate address WhatsApp sends with the message, or through the local
  LID store), so the LID and phone forms never split the history. A LID whose phone JID is
  not known yet is stored under the LID.
- **Only the prefix calls the bot.** A mention of the bot or a reply to it does not; a message
  without the prefix is stored but never triggers. Steps 2 and 3 above apply otherwise: the
  sender must pass the same sender check, and `sender_role`, quota and ntfy notices follow
  the same rules (the owner has no quota and no notice).
- **Text only.** Media in a DM is not downloaded or processed; the row keeps its `kind` and
  caption (a document's file name).

## Members and the monthly quota

`sender_policy` picks who may call the bot in an active group:

- **`allowlist`** (the default, so older configs keep working): only `allowed_senders`.
- **`members`**: any member of the group. Each call is then sorted by who made it:

| Who                    | `sender_role` | Quota           | ntfy notice |
| ---------------------- | ------------- | --------------- | ----------- |
| `owner`                | `owner`       | none            | no          |
| `allowed_senders`      | `trusted`     | none            | yes         |
| anyone else            | `member`      | `monthly_quota` | yes         |

The quota counts calls per person per calendar month in America/Sao_Paulo, so it starts over
at midnight on the 1st, Brasília time. A person is counted by phone JID whenever WhatsApp's LID
mapping knows it, so calling by LID in one group and by phone number in another does not give
anyone a second quota. The counts live in the `quota_usage` table of `messages.db`.

A member's call past the quota never reaches the webhook. The first one of the month gets one
reply, quoting it, with `quota_text` (default "Você já usou suas 10 chamadas do mês. O limite
volta no dia 1.", with the configured quota), and the owner gets an ntfy notice that the member
went over. Later calls that month are only logged. `POST /quota/reset` gives someone the full
quota back.

### ntfy notices

With `ntfy_topic_file` set, every call by anyone but the owner sends a notice to
`ntfy_server` (default `https://ntfy.sh`):

- title `Zapfast: /zap de <name>` (the configured prefix, and the sender's WhatsApp name);
- body `<group> · <n>/<quota> no mês · <text>` for a member, `<group> · <text>` for a trusted
  sender, with the text cut at 200 characters.

The topic is read from the file on each notice (for example the sops secret
`/run/secrets/ntfy_topic`), sent in the JSON body rather than the URL, and never logged: anyone
who knows it can read the notices. Each notice runs in the background with a 5 s timeout, so a
slow or failing ntfy server never delays or blocks a call; failures are only logged.

## Which groups are active

`group_policy` picks the rule:

- **`allowlist`** (the default, so older configs keep working): exactly the groups in
  `allowed_groups`. Other groups are ignored silently.
- **`owner_admin`**: every group the bot is in where the owner (`owner`, the phone JID and the
  LID of one person) is an admin or super admin, plus any group in `allowed_groups`.

Under `owner_admin` the bridge looks the group up (`GetGroupInfo`) on first use and caches the
answer. Any group event (members added or removed, promoted or demoted, the bot joining) and
every reconnect drop the cached answer; it also expires after an hour, and a failed lookup is
retried after a minute. The owner is matched by phone JID and by LID, including in
LID-addressed groups, using WhatsApp's LID mapping when the member list only carries one form.

With `owner_member_groups = true`, a group where the owner is a member but **not** an admin is
served too, for the owner alone; see [Owner-member groups](#owner-member-groups). Without it
(the default) such a group is not active.

In a group that is not active under `owner_admin`, nothing is stored. If **anyone** calls the
bot there (prefix, mention or reply), it answers once, quoting the message, with
`refusal_text` (default "Só funciono em grupos em que o Victor é admin."). It never reacts and
never calls the webhook, and it refuses at most once per group per hour, so the refusal cannot
be used to make the bot spam a group. A group whose lookup failed gets no refusal.

### Owner-member groups

`owner_member_groups = true` (default `false`, `owner_admin` only) adds a second tier: groups
where the owner is a member but not an admin. In such a group:

- every message is stored, and media is downloaded and transcribed, exactly as in an active
  group, so a call by the owner has the whole group as context;
- only the owner may call the bot (prefix or mention, or a reply to the bot unless
  `reply_trigger = false`), matched by phone JID or LID like `sender_role = "owner"`. Anyone
  else who calls it, `allowed_senders` included, gets the refusal treatment above (once per
  group per hour, quoted, no reaction, no webhook, no quota used), but with
  `owner_only_refusal_text` (default "Aqui só o Victor pode me chamar."), since the bot does
  work there, for the owner. Set it to `""` to send `refusal_text` instead. Their messages are
  still stored as context;
- `POST /send` may write there, to answer the owner;
- its history is private to the owner, like a DM: `GET /messages` and `GET /media` without
  `chat=` leave it out, and `chat=<that group>` returns it;
- the webhook payload says `"group_access": "owner_member"`;
- the media endpoints that name a chat (`POST /media/fetch`, `/media/retry`, `/media/import`,
  `/media/description` and `GET /media/file`) accept it like an active group. Below, a
  *served* group is an active group or an owner-member group.

A group in `allowed_groups` stays fully active whatever the owner's role. The status follows
the same cache and group events as `owner_admin`: when the owner is promoted the group becomes
fully active, when demoted it goes back to owner-only, and when the owner leaves nothing more
is stored; the rows already stored stay, but `chat=` then answers 403 and they never appear
without it.

## Security model

- **Dedicated number.** Link a number used only by the bot, never a personal account. If
  WhatsApp bans it, nothing else is lost.
- **Allowlists, default deny.** Only served groups are stored and answered in; only
  `allowed_senders` can trigger (only the owner in an owner-member group). `POST /send`
  refuses (403) any chat that is neither a served group nor listed in `dm_targets`, before
  looking at the rest of the request, so a confused or compromised caller cannot make the bot
  write anywhere else.
- **Direct messages: only `dm_targets`.** `dm_targets` (empty by default) lists the private
  chats the bridge serves: `POST /send` may write to them, and their messages are stored and
  may call the bot with the prefix. Every other direct message is ignored and never stored.
  Nothing is implicit: `owner` does not make the owner a target, and a target is matched only
  as listed or through the other address (phone JID or LID) the message or the local LID
  store gives for that same entry. Proactive messages to private chats carry more ban risk
  than replies in groups, so keep the list to the owner and the volume low. Logs cut a DM
  chat or sender to its last 4 digits and never hold the text.
- **DM history is private to the owner.** A DM is context only for calls made in that DM.
  `GET /messages` and `GET /media` without `chat=` never return DM rows; DM content is
  returned only when `chat=` names that DM, and only while it is in `dm_targets`. A group
  trigger never carries DM content: a quoted message is looked up in the group's own chat
  only, and `POST /send` to a group cannot quote a DM message.
- **`owner_admin` trade-off.** With `group_policy = "owner_admin"` the set of served groups is
  no longer written down: the bridge stores every message of every group where the owner is an
  admin and the bot is a member, and the Orca bot can read them through `GET /messages`. Anyone
  who makes the owner an admin of a group and adds the bot turns that group on. Keep
  `allowlist` if you want to approve each group explicitly.
- **`owner_member_groups` trade-off.** Turning it on widens what is stored to every group the
  owner and the bot are both members of, even where the owner has no say over who joins or
  who adds the bot; anyone who adds the owner and the bot to a group turns its storage on. It
  never widens who can spend a run (only the owner calls there) and its content follows the
  DM rule: returned only when `chat=` names the group, never in listings across chats, and a
  trigger from another chat never carries it (quoted lookups stay in the trigger's own chat).
  Leave it off unless the owner wants the bot in groups they do not administer.
- **Localhost only.** The HTTP API has no authentication of its own. zap-bridge refuses to
  start if `listen` is not a loopback address (`127.0.0.1`, `::1` or `localhost`).
- **`members` trade-off.** With `sender_policy = "members"` anyone in an active group can
  start a run. The monthly quota bounds what each person can spend, and the ntfy notices show
  the owner every call; the webhook gets `sender_role` so the Orca bot can limit what it shares
  with members.
- **Secrets stay out of git and the Nix store.** The webhook URL is the main secret; the ntfy
  topic stays in its own file (`ntfy_topic_file`) and is never logged. Put it in
  `config.toml` (gitignored, `chmod 600`) or in the `ZAP_BRIDGE_WEBHOOK_URL` environment
  variable, for example through a systemd `EnvironmentFile`. It is never logged. The repo ships
  only `config.example.toml`.
- **Local state.** The WhatsApp session (`session.db`) and the message log (`messages.db`)
  live in `~/.local/state/zap-bridge/`, created with mode `0700`. Anyone who can read
  `session.db` can act as the bot, so treat it like a password.
- **Media stays local.** Downloaded media, thumbnails, video frames and transcripts live in
  `~/.local/state/zap-bridge/media/` (directories `0700`, files `0600`) and in `messages.db`.
  Transcription runs locally with whisper.cpp; nothing is uploaded anywhere. The only way out
  is the localhost API, which the Orca bot uses to read the files it describes.
- **One stable connection.** See below.

### Connection stability and ban risk

Rapid connect/disconnect cycles look like abuse to WhatsApp and raise the risk of a ban, so
zap-bridge keeps a single long-lived connection:

- `run` calls `Connect` once. From then on whatsmeow's built-in auto-reconnect handles drops,
  with a growing delay (0 s, 2 s, 4 s, …), including when the first connect fails at boot.
  zap-bridge itself never reconnects on errors.
- If WhatsApp logs the device out, or the session is opened elsewhere ("stream replaced"),
  zap-bridge exits with status **3** instead of reconnecting. The systemd unit does not restart
  on status 3: run `zap-bridge login` again.
- The [reply watchdog](#reply-watchdog) is off by default. When on, it sends at most one
  extra message per unanswered call (the `watchdog_text` apology), only in a chat that is
  still served, and never with a `reply_watchdog` under 30 s, so a slow run cannot turn into
  a burst of bot messages. Keep the timeout well above a normal run's length.
- On other crashes the systemd unit restarts slowly: 60 s between attempts and at most 5 starts
  in 30 minutes, then it stays down until someone looks.

## Commands

| Command                                  | What it does                                                     |
| ---------------------------------------- | ---------------------------------------------------------------- |
| `zap-bridge login`                       | Link the bot's number by scanning a QR code in the terminal.     |
| `zap-bridge join <link-or-code>...`      | Join groups through invite links; one result line per link.      |
| `zap-bridge groups`                      | List the groups the bot is in, with JIDs and whether active.     |
| `zap-bridge run`                         | Run the bridge: store messages, call the webhook, serve the API. |

All commands take `-config <path>` and `-log-level DEBUG|INFO|WARN|ERROR`. The one-shot
commands (`login`, `join`, `groups`) wait for WhatsApp's background sync to settle before they
disconnect, usually a few seconds and at most 20 s (60 s right after `login`), so the session
is left complete and no errors are logged on the way out.

## Setup

Requirements: Nix with flakes (or Go 1.26+), and a phone with the bot's WhatsApp number.

### 1. Build

```sh
nix build github:v1cferr/zap-bridge   # or, in a clone: nix build
# without Nix:
CGO_ENABLED=0 go build ./cmd/zap-bridge
```

### 2. Link the bot's number

```sh
zap-bridge login
```

On the bot's phone open WhatsApp › Settings › Linked devices › Link a device and scan the QR
code printed in the terminal. The session is saved to `~/.local/state/zap-bridge/session.db`.

### 3. Add the bot by invite link

In each family group, a group admin opens the group info › Invite via link › Copy link, and
sends you the link. Then join all of them in one go:

```sh
zap-bridge join https://chat.whatsapp.com/AbCdEf... https://chat.whatsapp.com/GhIjKl...
```

```text
JOINED 120363000000000000@g.us Family
ALREADY 120363000000000001@g.us Cousins
FAILED https://chat.whatsapp.com/MnOpQr... invite link revoked
```

Bare codes (the part after `chat.whatsapp.com/`) work too. `join` waits 5 s between joins to
stay low-volume, keeps going past failures and exits non-zero if any link failed. Groups that
require admin approval need an admin to accept the request on the phone. Treat invite links
as secrets: anyone holding one can join the group. Adding the bot's number to the groups by
hand works as well.

### 4. Find the group JIDs

```sh
zap-bridge groups
```

```text
JID                      NAME     MEMBERS  ACTIVE (owner_admin)
120363000000000000@g.us  Family   12       ACTIVE: owner admin
120363000000000001@g.us  Cousins  30       no: owner not admin
120363000000000002@g.us  School   80       no: owner not in group
```

The last column applies the configured `group_policy`: `ACTIVE: allowlist` for groups in
`allowed_groups`, and `no: not in allowed_groups` for the others under `allowlist`. With
`owner_member_groups = true`, a group where the owner is a member but not an admin shows
`OWNER ONLY: owner member` instead of `no: owner not admin`.

### 5. Write the config

```sh
mkdir -p ~/.config/zap-bridge
cp config.example.toml ~/.config/zap-bridge/config.toml
chmod 600 ~/.config/zap-bridge/config.toml
$EDITOR ~/.config/zap-bridge/config.toml
```

| Key                       | Default                     | Meaning                                                                   |
| ------------------------- | --------------------------- | ------------------------------------------------------------------------- |
| `group_policy`            | `allowlist`                 | `allowlist` or `owner_admin` (see above).                                 |
| `owner`                   | (required for owner_admin)  | The owner's phone JID and LID (`owner_admin`, `members`).                 |
| `allowed_groups`          | (required for allowlist)    | Group JIDs (`…@g.us`) always served.                                      |
| `allowed_senders`         | empty (nobody can trigger)  | Phone JIDs (`…@s.whatsapp.net`) and/or LIDs (`…@lid`).                    |
| `dm_targets`              | empty (no DMs)              | Private chats served: stored, `/zap` and `POST /send`.                    |
| `owner_member_groups`     | `false`                     | Serve owner-member groups for the owner alone (owner_admin).              |
| `refusal_text`            | "Só funciono em grupos…"    | Reply to a call in a group that is not active (owner_admin).              |
| `owner_only_refusal_text` | "Aqui só o Victor pode…"    | Reply to a non-owner call in an owner-member group. `""`: `refusal_text`. |
| `sender_policy`           | `allowlist`                 | `allowlist` or `members` (see above).                                     |
| `monthly_quota`           | `10`                        | Calls per member per month, under `members`.                              |
| `quota_text`              | "Você já usou suas 10…"     | Reply, once a month, to a member over the quota.                          |
| `ntfy_topic_file`         | empty (no notices)          | File holding the ntfy topic, e.g. `/run/secrets/ntfy_topic`.              |
| `ntfy_server`             | `https://ntfy.sh`           | ntfy server for the notices.                                              |
| `reply_watchdog`          | empty (off)                 | Wait per stage for an answer before retry, then apology (≥ `30s`).        |
| `watchdog_text`           | "Demorei aqui e não…"       | Reply quoting a call still unanswered after the retry.                    |
| `prefix`                  | `/zap`                      | Command prefix.                                                           |
| `reply_trigger`           | `true`                      | A reply quoting the bot calls it. `false`: prefix or mention.             |
| `webhook_url`             | (required)                  | Orca bot webhook. Secret. `ZAP_BRIDGE_WEBHOOK_URL` wins.                  |
| `listen`                  | `127.0.0.1:8787`            | HTTP API address. Loopback only.                                          |
| `state_dir`               | `~/.local/state/zap-bridge` | Session and message databases (`$XDG_STATE_HOME` honored).                |
| `media_max_mb`            | `64`                        | Largest media file downloaded, in MB.                                     |
| `download_stickers`       | `true`                      | Download stickers; animated ones get 3 frames. `false` skips them.        |
| `whisper_model`           | empty (no transcripts)      | whisper.cpp ggml model path. `ZAP_BRIDGE_WHISPER_MODEL` wins.             |
| `transcribe_language`     | `pt`                        | whisper language code (`pt`, `en`, …, or `auto`).                         |
| `video_frames`            | `4`                         | Evenly spaced frames extracted from each video (1-32).                    |
| `import_root`             | empty (imports disabled)    | Only directory `POST /media/import` may copy files from.                  |

The config path defaults to `$XDG_CONFIG_HOME/zap-bridge/config.toml`
(`~/.config/zap-bridge/config.toml`); override it with `-config <path>` on any command.

To find a sender's JID, look at the `sender` field in `GET /messages` after they write in the
group. In groups using LID addressing the sender is a `…@lid`; listing the phone JID still works
when WhatsApp provides it as the alternative address, but listing both is the safest.

### 6. Run

```sh
zap-bridge run
curl -s localhost:8787/healthz
```

### 7. Run it as a service (NixOS / home-manager)

The flake exports `homeManagerModules.default` and `nixosModules.default`. Both define
`services.zap-bridge` and a systemd **user** unit `zap-bridge.service`.

Add the input to your system flake (for example in
`~/Projects/GitHub/v1cferr/dotfiles/flake.nix`):

```nix
inputs.zap-bridge = {
  url = "github:v1cferr/zap-bridge";
  inputs.nixpkgs.follows = "nixpkgs";
};
```

With home-manager, import the module and enable it:

```nix
{ inputs, ... }:
{
  imports = [ inputs.zap-bridge.homeManagerModules.default ];

  services.zap-bridge = {
    enable = true;
    # Optional: keep the webhook secret in a file with ZAP_BRIDGE_WEBHOOK_URL=...
    # A leading "-" makes it optional. Use a string path, never a Nix path,
    # so the secret is not copied into the world-readable store.
    environmentFile = "-/home/me/.config/zap-bridge/env";
    # configFile = "/home/me/.config/zap-bridge/config.toml";  # default: XDG path
    # Optional: whisper.cpp model for audio/video transcripts (see "Media").
    # whisperModel = "/home/me/.local/state/zap-bridge/models/ggml-small.bin";
    # logLevel = "INFO";
  };
}
```

Or, as a NixOS module (the unit is installed for all users but only starts for `user`):

```nix
{
  imports = [ inputs.zap-bridge.nixosModules.default ];
  services.zap-bridge = {
    enable = true;
    user = "me";
  };
}
```

After rebuilding, link the device once by hand (`zap-bridge login`), write the config, then:

```sh
systemctl --user enable --now zap-bridge.service
journalctl --user -u zap-bridge -f
```

If the service stops with status 3, the session is gone: run `zap-bridge login` and
`systemctl --user restart zap-bridge`. To keep it running while you are logged out, enable
lingering: `loginctl enable-linger $USER` (or `users.users.<name>.linger = true` on NixOS).

## Media

The groups carry photos, PDFs, voice notes and videos that the Orca bot cannot read from text
alone. zap-bridge keeps a local copy of each item plus text the bot can use: a transcript for
audio and video, frames for video, and a description the bot itself writes after looking at
an image or a PDF.

**Behavior change:** stickers used to be skipped unless `download_stickers = true`. They
are now downloaded by default, like other media: a served group's stickers fill the media
directory and, when animated, the processing queue. Set `download_stickers = false` to keep
the old behavior.

### What is stored where

| What                           | Where                                                         |
| ------------------------------ | ------------------------------------------------------------- |
| Media file                     | `state_dir/media/<chat>/<id>.<ext>`                           |
| Thumbnail of expired media     | `state_dir/media/<chat>/<id>.thumb.jpg`                       |
| Video frames                   | `state_dir/media/<chat>/<id>.frames/<n>.jpg`                  |
| Animated sticker frames        | `state_dir/media/<chat>/<id>.frames/<n>.png`                  |
| Sound of an audio sticker      | `state_dir/media/<chat>/<id>.audio`                           |
| Metadata, transcript, captions | `media` table of `messages.db`                                |

Directories are `0700` and files `0600`. Nothing leaves the machine: see the
[security model](#security-model).

### How items get there

- **New messages** in served groups: images, videos (GIFs and round video notes included),
  audio (voice notes included), documents and stickers are downloaded as soon as they arrive.
  `download_stickers = false` skips stickers. Files larger than `media_max_mb` are recorded as
  `failed`. A downloaded file whose SHA-256 does not match the `fileSHA256` the message
  announced is recorded as `failed` too. Lottie stickers (`application/was`, vector
  animations) are recorded as `failed` with `"error": "unsupported lottie sticker"` and never
  downloaded.
- **History**: the Orca bot posts old media messages to `POST /media/fetch`. These items are
  not in the messages table, only in the media table.
- Downloads run one at a time, at least 2 s apart, through the bridge's single connection.
  Downloads interrupted by a restart resume when it reconnects.
- When WhatsApp's CDN refuses a file (403 for a stale path, 404/410 for a removed one), the
  bridge asks the phone to upload it again (a media retry) and waits up to 30 s for the new
  path. If that fails too the item becomes `expired`, and the message's embedded JPEG
  thumbnail (`jpegThumbnail` of image, video and document messages), when it has one, is
  saved in its place and flagged `"thumbnail_only": true`. `POST /media/retry` tries again
  later. At startup, expired items without a file get the thumbnail of their stored message.
  The thumbnail only exists if the posted `message_b64` includes it (for an image, field 16 of
  `imageMessage`).
- **Files you already have**: `POST /media/import` copies a file from `import_root` (for
  example another WhatsApp client's cache) into the store as `downloaded`.

Download status (`status`): `pending`, `downloaded`, `expired` or `failed` (`error` says why).

### Pre-processing

A background worker processes downloaded audio, video and animated stickers one at a time.
Its queue is the `processing` column, so it resumes after a restart.

- **Audio and voice notes**: converted to 16 kHz WAV with ffmpeg and transcribed locally by
  whisper.cpp (`whisper-cli`) in `transcribe_language` (default `pt`). Without a
  `whisper_model` the item is marked `skipped`.
- **Video**: `video_frames` (default 4) evenly spaced JPEG frames, plus a transcript of the
  audio track. A video without audio keeps its frames; `processing_error` notes the missing
  transcript.
- **Animated stickers** (multi-frame WebP): 3 evenly spaced PNG frames, composited the way a
  player shows them (blending and disposal applied). `animated` is set from the message and
  checked against the file's header. Frames are decoded in-process with
  `golang.org/x/image/webp`, one at a time onto a single canvas, stopping at the last frame
  needed, so no extra program is needed. Before any pixel is decoded, the RIFF headers are
  checked: a file over 5 MB, a canvas over 1024 px per side, more than 500 frames or more than
  64 Mpixels to decode marks the item `processing: failed` at download time, so it is never
  queued or retried. One extraction is also limited to 30 s. A decoder panic marks the item
  `failed` instead of crashing the bridge.
- **Audio stickers** (a sticker with a sound, sent as `audioStickerMessage`): the sticker is
  indexed like any other, and its Opus sound is downloaded next to it as one more paced
  download and transcribed like a voice note into the item's `transcript`. Without a
  `whisper_model` the transcript is skipped and `processing_error` says so; if the sound
  cannot be downloaded or its hash does not match, the sticker is kept without it.
- **Images, static stickers and documents**: nothing; the Orca bot reads images, static
  stickers (WebP, at `path`) and PDFs itself and posts a description. `.docx`, `.xlsx` and
  the like are only kept.

Processing state (`processing`): `none`, `queued`, `running`, `done`, `skipped` or `failed`
(`processing_error` says why).

The Nix package puts `ffmpeg`, `ffprobe` and `whisper-cli` on the service's `PATH`. Without
Nix, install ffmpeg and whisper.cpp yourself.

### Whisper model

whisper.cpp needs a ggml model file; none is bundled. For Portuguese, `ggml-small` (466 MB) is
a good balance on a CPU; `ggml-medium` (1.5 GB) is more accurate and slower. Download one into
the state dir:

```sh
mkdir -p ~/.local/state/zap-bridge/models
curl -L --fail -o ~/.local/state/zap-bridge/models/ggml-small.bin \
  https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-small.bin
# or, with whisper-cpp from nixpkgs (downloads into the current directory):
#   cd ~/.local/state/zap-bridge/models && nix shell nixpkgs#whisper-cpp -c whisper-cpp-download-ggml-model small
```

Then set `whisper_model` in `config.toml`, or `services.zap-bridge.whisperModel` in the Nix
module, to that path and restart the service. Items processed before the model existed stay
`skipped`.

## Webhook payload

On every trigger zap-bridge sends `POST <webhook_url>` with `Content-Type: application/json`:

```json
{
  "chat": "120363000000000000@g.us",
  "chat_kind": "group",
  "group_access": "owner_admin",
  "chat_name": "Family",
  "id": "3EB0C767D26A1D8E6E2B",
  "sender": "5511999999999@s.whatsapp.net",
  "sender_name": "Alice",
  "sender_role": "member",
  "quota_used": 3,
  "text": "/zap what time is dinner?",
  "timestamp": "2026-12-08T22:15:04Z",
  "quoted": {
    "id": "3EB0828D74358089BC3066",
    "sender": "5511988888888@s.whatsapp.net",
    "sender_name": "Bob",
    "text": "Vida Vet flyer",
    "kind": "image",
    "timestamp": "2026-12-08T22:10:11Z",
    "media": {
      "type": "image",
      "mime": "image/jpeg",
      "path": "/var/lib/zap-bridge/media/120363000000000000/3EB0828D74358089BC3066.jpg",
      "status": "downloaded",
      "description": "A flyer of the Vida Vet clinic with its address and phone number."
    }
  }
}
```

- `chat_kind` is `group`, or `dm` for a private chat in `dm_targets`. For a DM, `chat` is the
  chat's canonical id (the phone JID when known, see [Direct messages](#direct-messages)),
  `chat_name` is the sender's WhatsApp name, and the answer goes to `POST /send` with that
  same `chat`.
- `group_access` is the group's tier: `owner_admin`, `allowlist` (listed in `allowed_groups`)
  or `owner_member` (an [owner-member group](#owner-member-groups): the caller is always the
  owner, and the group's content is private to the owner). Absent for a DM.
- `text` is the full message text, prefix included (for an image or video it is the caption).
- `sender` may be a LID (`…@lid`) in groups that use LID addressing.
- `sender_name` is the sender's WhatsApp name (push name).
- `sender_role` is `owner` (listed in `owner`), `trusted` (in `allowed_senders`) or `member`
  (anyone else, only under `sender_policy = "members"`).
- `quota_used` is the member's calls this month, this one included; `0` for the owner and
  trusted senders, who have no quota.
- `timestamp` is RFC 3339, UTC.
- `quoted` is present only when the call replied to (quoted) another message. Its fields come
  from the bridge's stored copy of that message; `media` appears when the quoted message has a
  stored media item, with its `transcript` (audio/video) or `description` when one exists. A
  quoted message the bridge never stored (sent before the bot joined the group) falls back to
  the copy WhatsApp embeds in the reply: `id` and `sender` are always set, `text` and `kind`
  when that copy carries them, and `sender_name`, `timestamp` and `media` are absent.
- `retry` is `1` when the [reply watchdog](#reply-watchdog) re-sends a call nobody answered;
  absent on the first delivery. Everything else is the payload of the first delivery, so the
  receiver can tell the two apart by `chat` + `id` and should not start a second run if the
  first one is still alive.

Delivery is retried on network errors, 5xx, 408 and 429, up to 5 tries with backoff
2 s → 4 s → 8 s → 16 s. Other 4xx responses are not retried. Every failure is logged. The
webhook should answer quickly (2xx) and do the work asynchronously, then reply with
`POST /send` using `quote_id` = the payload's `id`.

### Reply watchdog

Off by default. With `reply_watchdog = "3m"` every call that reaches the webhook stays
pending until a `POST /send` to the same chat quotes it (`quote_id` = the payload's `id`); a
send without `quote_id`, or quoting another message, does not count.

1. After one `reply_watchdog` with no answer, the same payload is sent again once, with
   `"retry": 1`, and a warning is logged. The retry is not a new call: it does not count
   against the monthly quota and sends no ntfy notice.
2. After another `reply_watchdog` with no answer, the bot replies in the chat, quoting the
   call, with `watchdog_text`, clears the ⏳ reaction, logs it and stops waiting. A late
   `POST /send` quoting the call still goes through like any other send.

Pending calls live in memory only: a restart forgets them, and nothing is re-sent or
apologized for after it. At most 256 calls are tracked; when full, the oldest is forgotten.
Before the retry and the apology the chat is checked again: if it is no longer served (a
group the policy stopped serving, a DM removed from `dm_targets`), nothing is sent. Only
admitted calls are tracked: refusals, quota replies, members over the quota and messages that
do not call the bot never are.

## HTTP API

Bound to `listen` (default `127.0.0.1:8787`). All bodies are JSON; errors are
`{"error": "..."}`.

### `POST /send`

```json
{ "chat": "120363000000000000@g.us", "text": "Dinner is at 8.", "quote_id": "3EB0C767D26A1D8E6E2B" }
```

Sends `text` to `chat`, as a reply to `quote_id` when given, then clears the ⏳ reaction on the
quoted message and, with the [reply watchdog](#reply-watchdog) on, stops waiting on that call.
Returns `200 {"id": "<new message id>", "timestamp": "..."}`.

`chat` may be an active group or an [owner-member group](#owner-member-groups). It may also be
a private chat listed in `dm_targets` (`…@s.whatsapp.net` or `…@lid`):

```json
{ "chat": "5511999999999@s.whatsapp.net", "text": "Reminder: dentist at 3 pm." }
```

A direct message is stored under the chat's canonical id like any other DM message, so it
shows up in the DM history; it may quote a stored message of that DM (`quote_id`, usually the
trigger's `id`), which also clears the ⏳. Each DM send is logged with the target cut to its
last 4 digits, never the text.

| Status | When                                                                    |
| ------ | ----------------------------------------------------------------------- |
| 400    | Bad JSON, unknown field, missing `chat`, empty `text`.                  |
| 403    | `chat` is neither a served group nor in `dm_targets`. Nothing is sent.  |
| 404    | `quote_id` is not a stored message of that chat.                        |
| 502    | WhatsApp refused or failed to send.                                     |

### `GET /messages?chat=&since=&limit=`

Read-only context. Returns `{"messages": [...]}`, oldest first: the latest `limit` messages
newer than `since`.

- `chat`: a group JID that is active or owner-member, or a private chat in `dm_targets` by
  either its phone JID or its LID (403 otherwise). Omit for all active groups; DMs and
  owner-member groups are never included then.
- `since`: RFC 3339 time or unix seconds. Optional.
- `limit`: default 50, max 500.

Each message:

```json
{
  "chat": "120363000000000000@g.us",
  "id": "3EB0C767D26A1D8E6E2B",
  "sender": "5511999999999@s.whatsapp.net",
  "sender_name": "Alice",
  "timestamp": "2026-12-08T22:15:04Z",
  "text": "/zap what time is dinner?",
  "quoted_id": "",
  "kind": "text"
}
```

`kind` is one of `text`, `image`, `video`, `audio`, `document`, `sticker`, `reaction`,
`location`, `contact`, `poll`, `other`. For a reaction, `text` is the emoji and `quoted_id` the
message it reacts to. The bot's own replies are stored too, with `sender_name` `zap-bridge`.

A message with a stored media item also carries a short summary:

```json
"media": {
  "kind": "image",
  "mime": "image/jpeg",
  "path": "/home/me/.local/state/zap-bridge/media/120363000000000000@g.us/3EB0C767D26A1D8E6E2B.jpg",
  "status": "downloaded",
  "description": "A handwritten dinner menu for Saturday."
}
```

`file_name` (documents), `animated` and `frames` (animated stickers, videos) and
`description` appear only when present. Use `GET /media` for the transcript.

### `POST /media/fetch`

Downloads one historical media message.

```json
{
  "chat": "120363000000000000@g.us",
  "id": "3EB0C767D26A1D8E6E2B",
  "sender": "5511999999999@s.whatsapp.net",
  "timestamp": 1733700000,
  "message_b64": "GqQBCj9odHRwczovL21tZy53aGF0c2FwcC5uZXQv..."
}
```

`message_b64` is a serialized `waE2E.Message` protobuf in base64 (field 3 `imageMessage`, 7
`documentMessage`, 8 `audioMessage`, 9 `videoMessage`, 26 `stickerMessage`, 66 `ptvMessage`,
…, with `directPath`, `mediaKey`, `fileSHA256` and `fileEncSHA256`). Wrapped messages are
accepted as is: ephemeral and view-once messages, `audioStickerMessage` (134) and
`lottieStickerMessage`, documents with a caption and edits are unwrapped first. `timestamp`
is unix seconds or an RFC 3339 string. The request blocks until the download ends and returns
the media item (below) with `status` `downloaded`, `expired` or `failed`.

Re-posting an item that is `downloaded` returns it without downloading again; a `failed` or
`expired` one is tried again with the posted message.

With `"skip_download": true` the bridge never contacts WhatsApp: it records a new item as
`pending`, or replaces the stored message of an item that is not downloaded and, if the item
is `expired`, saves the new message's thumbnail. Use it to attach thumbnails to items that
already expired without waiting for a media retry each.

| Status | When                                                                         |
| ------ | ---------------------------------------------------------------------------- |
| 400    | Bad JSON or base64, not a `waE2E.Message`, no media, or a sticker while off. |
| 403    | `chat` is not a served group. Nothing is recorded or downloaded.             |
| 503    | WhatsApp is not connected; try again later.                                  |

### `POST /media/retry`

```json
{ "chat": "120363000000000000@g.us", "id": "3EB0C767D26A1D8E6E2B" }
```

Downloads a `failed` or `expired` item again from the message stored with it (media retry
included) and returns the item. A `downloaded` item is returned as is. 403 for a group that
is not served, 404 for an unknown item, 409 when the item has no stored message (post it to
`/media/fetch` instead), 503 when WhatsApp is not connected.

### `POST /media/import`

```json
{
  "chat": "120363000000000000@g.us",
  "id": "3EB0C767D26A1D8E6E2B",
  "sender": "5511999999999@s.whatsapp.net",
  "timestamp": 1733700000,
  "kind": "image",
  "mime": "image/jpeg",
  "file_name": "",
  "path": "/home/me/zapfast/Media/5511999999999_s.whatsapp.net-3EB0C767D26A1D8E6E2B.jpg"
}
```

Copies a local file into the media store as `downloaded` (then processed like a download)
and returns the item. Meant for media WhatsApp no longer serves but that the owner still has,
for example in ZapFast's cache, whose files are named
`<sender_jid_with_underscores>-<msgid>.<ext>`. `kind` is `image`, `video`, `audio`, `document`
or `sticker`; `mime`, `file_name`, `sender` and `caption` are optional. The source is left in
place. A `downloaded` item is left alone; a `failed` or `expired` one is replaced.

`path` must be absolute and lie under `import_root`, both as written and after resolving
symlinks. Imports are disabled while `import_root` is empty (the default).

| Status | When                                                                     |
| ------ | ------------------------------------------------------------------------ |
| 400    | Bad JSON, relative path, not a regular file, missing `id` or bad `kind`. |
| 403    | Imports disabled, `path` outside `import_root`, or group not served.     |
| 404    | `path` does not exist.                                                   |
| 413    | The file is larger than `media_max_mb`.                                  |

### `GET /media?chat=&since=&status=&undescribed=&limit=`

Returns `{"media": [...]}`, oldest first: the latest `limit` items newer than `since` (by
message time), in active groups only. DM media is not downloaded, so there are no DM items.

- `chat`: a group JID; must be active or owner-member (403 otherwise). Omit for all active
  groups; owner-member groups are never included then.
- `since`: RFC 3339 time or unix seconds.
- `status`: `pending`, `downloaded`, `expired` or `failed`.
- `undescribed=1`: only items without a description (the bot's work list).
- `limit`: default 50, max 500.

Each item:

```json
{
  "chat": "120363000000000000@g.us",
  "id": "3EB0C767D26A1D8E6E2C",
  "sender": "5511999999999@s.whatsapp.net",
  "timestamp": "2026-12-08T22:15:04Z",
  "kind": "video",
  "mime": "video/mp4",
  "caption": "Lunch at grandma's",
  "size": 2483120,
  "file_sha256": "5c1d9e0f…",
  "path": "/home/me/.local/state/zap-bridge/media/120363000000000000@g.us/3EB0C767D26A1D8E6E2C.mp4",
  "status": "downloaded",
  "processing": "done",
  "transcript": "Olha quem chegou...",
  "frames": [
    "/home/me/.local/state/zap-bridge/media/120363000000000000@g.us/3EB0C767D26A1D8E6E2C.frames/0.jpg"
  ],
  "description": "Family lunch around a long table, about ten people.",
  "described_at": "2026-12-09T10:00:00Z"
}
```

Empty optional fields (`file_name`, `caption`, `file_sha256`, `animated`, `error`,
`processing_error`, `transcript`, `frames`, `description`, `described_at`) are left out.
`file_sha256` is the hex SHA-256 of the file: as the message announces it until the item is
downloaded, then as computed from the file itself. `animated` marks an animated sticker. An
`expired` item whose `path` is the message's thumbnail has `"thumbnail_only": true`; the GET
`/messages` summary carries the same flag.

### `GET /media/file?chat=&id=&frame=`

Serves the item's file with its MIME type: the media itself, the thumbnail when the item is
`expired`, or frame `n` (0-based) with `frame=n`: a JPEG for a video, a PNG for an animated
sticker. 403 for a group that is not served,
404 for an unknown item or frame, or an item without a file.

### `POST /media/description`

```json
{ "chat": "120363000000000000@g.us", "id": "3EB0C767D26A1D8E6E2B", "description": "A dinner menu." }
```

Stores the bot's description and sets `described_at`; returns the item. 400 for an empty
description, 403 for a group that is not served, 404 for an unknown item.

Descriptions of stickers and images are cached by `file_sha256` within a chat: saving one also
fills every undescribed, downloaded sticker or image of the same chat with the same hash, and
a new item of that chat whose download succeeded, with the hash checked against the file,
arrives with that description (and `described_at`). The cache never crosses chats, so a
description written in an owner-member group never reaches a group served to its members, and
a message that only announces a hash learns nothing. Items that already have a description
keep it. Other kinds keep per-item descriptions.

### `GET /quota?month=`

This month's quota usage, or that of `month` (`YYYY-MM`, America/Sao_Paulo), most calls first:

```json
{
  "month": "2026-12",
  "sender_policy": "members",
  "monthly_quota": 10,
  "usage": [
    { "sender": "5511999999999@s.whatsapp.net", "name": "Alice", "month": "2026-12", "count": 10, "warned": true }
  ]
}
```

`warned` means the over-quota reply was already sent this month.

### `POST /quota/reset`

```json
{ "sender": "5511999999999@s.whatsapp.net" }
```

Forgets the sender's usage this month: they get the full quota back, and the over-quota reply
again if they run out. A LID is resolved to the phone JID the usage is kept under. Returns
`200 {"sender": "...", "month": "2026-12", "reset": true|false}`, `reset` being false when there
was nothing to forget; 400 when `sender` is not a phone JID or a LID.

### `GET /healthz`

`200 {"ok": true, "connected": true|false}`.

## Career Intelligence

`tools/career-intel` is a separate command-line tool the bot's `career-intel` skill calls to
analyse job postings: it resolves public postings, verifies extractions against their source text
and scores them against the owner's career profile. It is not part of the bridge and changes
nothing in it. See [`tools/career-intel/README.md`](tools/career-intel/README.md) and
[`docs/career-intelligence/architecture.md`](docs/career-intelligence/architecture.md).

## Development

```sh
nix develop            # Go, gopls, markdownlint-cli2
go test ./...
go build ./...
nix build
```

The bridge logic (`internal/bridge`) talks to WhatsApp only through the `WAClient` interface,
so the handlers are tested with a fake client and never need a live connection.

| Path                 | Contents                                               |
| -------------------- | ------------------------------------------------------ |
| `cmd/zap-bridge`     | CLI: `login`, `join`, `groups`, `run`.                 |
| `internal/bridge`    | Group policy, triggers, webhook, media, HTTP API.      |
| `internal/config`    | `config.toml` loading and validation.                  |
| `internal/store`     | `messages.db`: messages and media (pure-Go SQLite).    |
| `internal/wa`        | whatsmeow session and the `WAClient` adapter.          |
| `nix/`               | Packages and the home-manager / NixOS modules.         |
| `tools/career-intel` | Career Intelligence CLI (Python), its tests and skill. |

### CI quality gate

Every pull request and every push to `main` runs `.github/workflows/ci.yml`. All four jobs
must pass before a pull request can merge:

| Check  | What it runs                                                                         |
| ------ | ------------------------------------------------------------------------------------ |
| `test` | `gofmt -l` (fails on a diff), `go vet`, `go test -race -shuffle=on -count=1 ./...`   |
| `lint` | `golangci-lint` v2 with the linters in `.golangci.yml`                               |
| `vuln` | `govulncheck` against the Go vulnerability database                                  |
| `nix`  | `nix build`, `nix build .#career-intel` (ruff and its unit tests), `nix flake check` |

To run the same gate locally:

```sh
gofmt -l .                       # must print nothing
go vet ./...
go test -shuffle=on -count=1 ./...   # CI adds -race (needs cgo, so not in the dev shell)
nix shell nixpkgs#golangci-lint -c golangci-lint run ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
nix build && nix flake check
```

### Dependency updates

Dependency updates come from Renovate (`renovate.json`), weekly: Go modules, GitHub Actions
(kept pinned to commit SHAs) and the Nix flake inputs. Patch, digest and lock file
maintenance updates merge on their own once the four checks pass; minor and major updates
wait for a review.

A Go module update needs one more change than Renovate can make. `vendorHash` in
`nix/package.nix` is the hash of the vendored module tree, so every `go.mod`/`go.sum` change
invalidates it, and Renovate's hosted app cannot run the command that recomputes it.
`.github/workflows/vendor-hash.yml` closes that gap on Renovate's branches:

| Step | Who                    | What happens                                                           |
| ---- | ---------------------- | ---------------------------------------------------------------------- |
| 1    | Renovate               | Pushes the `go.mod`/`go.sum` bump; `nix` fails with a hash mismatch.   |
| 2    | `vendorHash / compute` | Recomputes the hash with `scripts/update-vendor-hash.sh`, read-only.   |
| 3    | `vendorHash / commit`  | Commits the new hash to the branch as `github-actions[bot]`.           |
| 4    | GitHub                 | The push starts the four checks again, now on the fix commit.          |
| 5    | GitHub                 | The checks pass and auto-merge squashes the pull request.              |

Step 4 depends on how the fix commit is pushed. GitHub holds the runs caused by a
`GITHUB_TOKEN` push until someone clicks **Approve workflows to run**, and checks from a
`workflow_dispatch` run do not count toward required status checks, so the workflow pushes
with a write deploy key when the `VENDOR_HASH_DEPLOY_KEY` secret is set:

| `VENDOR_HASH_DEPLOY_KEY` | Push uses      | After the fix commit                           |
| ------------------------ | -------------- | ---------------------------------------------- |
| set                      | the deploy key | Checks start on their own, with no one needed. |
| not set                  | `GITHUB_TOKEN` | Checks wait for one click on the pull request. |

To set it up once (the key can only push to this repository, and `main` stays behind its
ruleset):

```sh
key=$(mktemp -d)/vendor-hash
ssh-keygen -q -t ed25519 -N "" -C "zap-bridge vendorHash workflow" -f "$key"
gh repo deploy-key add "$key.pub" --allow-write --title "vendorHash workflow"
gh secret set VENDOR_HASH_DEPLOY_KEY < "$key"
rm -r "$(dirname "$key")"
```

The workflow only acts on `renovate/**` branches of this repository opened by
`renovate[bot]`, never on a fork. It cannot loop: the deploy key push starts it again, and
that run stops at once because the head commit is the fix. `gitIgnoredAuthors` in
`renovate.json` tells Renovate the fix commit is not a human edit, so it keeps rebasing the
branch; after a rebase the workflow fixes the new commit again.

After changing `go.mod` by hand, run the same script before pushing:

```sh
./scripts/update-vendor-hash.sh   # rewrites vendorHash in nix/package.nix
```
