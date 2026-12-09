# zap-bridge

WhatsApp group bridge that lets an Orca bot read group messages and answer when called.

zap-bridge logs into WhatsApp as a **dedicated bot number** (a WhatsApp Web multi-device
linked device, via [whatsmeow](https://github.com/tulir/whatsmeow)), sits in a few family
groups and:

1. stores every message from the active groups in a local SQLite database;
2. when an allowed person calls the bot, reacts ⏳ to the message and POSTs it to the Orca
   bot's webhook;
3. exposes a localhost-only HTTP API the Orca bot uses to read recent messages and to send its
   answer, which also clears the ⏳.

```text
WhatsApp group ──► zap-bridge ──(webhook POST)──► Orca bot
                      ▲                              │
                      └──── POST /send (localhost) ◄─┘
```

## When the bot is called

A message calls the bot only if all three checks pass, **in this order**:

1. **Active group**: the group is served under the `group_policy` (see
   [Which groups are active](#which-groups-are-active)). Anything else (other groups, direct
   messages) is not stored.
2. **Allowed sender**: the author is in `allowed_senders`, by phone JID or LID. Messages from
   other members are stored (as context) but never trigger.
3. **Trigger**: one of
   - the text starts with the prefix (default `/zap`): case-insensitive, leading spaces and
     newlines are ignored, and the prefix must end at a word boundary (`/zapper` does not
     count);
   - the message @mentions the bot (its phone JID or its LID);
   - the message is a reply (quote) to one of the bot's own messages.

A mention or a reply only satisfies step 3. It never lets a sender who is not on the list
through. The bot's own messages never trigger.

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

In a group that is not active under `owner_admin`, nothing is stored. If **anyone** calls the
bot there (prefix, mention or reply), it answers once, quoting the message, with
`refusal_text` (default "Só funciono em grupos em que o Victor é admin."). It never reacts and
never calls the webhook, and it refuses at most once per group per hour, so the refusal cannot
be used to make the bot spam a group. A group whose lookup failed gets no refusal.

## Security model

- **Dedicated number.** Link a number used only by the bot, never a personal account. If
  WhatsApp bans it, nothing else is lost.
- **Allowlists, default deny.** Only active groups are stored and answered in; only
  `allowed_senders` can trigger. `POST /send` refuses (403) any chat that is not an active
  group, before looking at the rest of the request, so a confused or compromised caller cannot
  make the bot write anywhere else.
- **`owner_admin` trade-off.** With `group_policy = "owner_admin"` the set of served groups is
  no longer written down: the bridge stores every message of every group where the owner is an
  admin and the bot is a member, and the Orca bot can read them through `GET /messages`. Anyone
  who makes the owner an admin of a group and adds the bot turns that group on. Keep
  `allowlist` if you want to approve each group explicitly.
- **Localhost only.** The HTTP API has no authentication of its own. zap-bridge refuses to
  start if `listen` is not a loopback address (`127.0.0.1`, `::1` or `localhost`).
- **Secrets stay out of git and the Nix store.** The webhook URL is the only secret. Put it in
  `config.toml` (gitignored, `chmod 600`) or in the `ZAP_BRIDGE_WEBHOOK_URL` environment
  variable, for example through a systemd `EnvironmentFile`. It is never logged. The repo ships
  only `config.example.toml`.
- **Local state.** The WhatsApp session (`session.db`) and the message log (`messages.db`)
  live in `~/.local/state/zap-bridge/`, created with mode `0700`. Anyone who can read
  `session.db` can act as the bot, so treat it like a password.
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
`allowed_groups`, and `no: not in allowed_groups` for the others under `allowlist`.

### 5. Write the config

```sh
mkdir -p ~/.config/zap-bridge
cp config.example.toml ~/.config/zap-bridge/config.toml
chmod 600 ~/.config/zap-bridge/config.toml
$EDITOR ~/.config/zap-bridge/config.toml
```

| Key               | Default                     | Meaning                                                      |
| ----------------- | --------------------------- | ------------------------------------------------------------ |
| `group_policy`    | `allowlist`                 | `allowlist` or `owner_admin` (see above).                    |
| `owner`           | (required for owner_admin)  | The owner's phone JID and LID, for `owner_admin`.            |
| `allowed_groups`  | (required for allowlist)    | Group JIDs (`…@g.us`) always served.                         |
| `allowed_senders` | empty (nobody can trigger)  | Phone JIDs (`…@s.whatsapp.net`) and/or LIDs (`…@lid`).       |
| `refusal_text`    | "Só funciono em grupos…"    | Reply to a call in a group that is not active (owner_admin). |
| `prefix`          | `/zap`                      | Command prefix.                                              |
| `webhook_url`     | (required)                  | Orca bot webhook. Secret. `ZAP_BRIDGE_WEBHOOK_URL` wins.     |
| `listen`          | `127.0.0.1:8787`            | HTTP API address. Loopback only.                             |
| `state_dir`       | `~/.local/state/zap-bridge` | Session and message databases (`$XDG_STATE_HOME` honored).   |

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

## Webhook payload

On every trigger zap-bridge sends `POST <webhook_url>` with `Content-Type: application/json`:

```json
{
  "chat": "120363000000000000@g.us",
  "chat_name": "Family",
  "id": "3EB0C767D26A1D8E6E2B",
  "sender": "5511999999999@s.whatsapp.net",
  "sender_name": "Alice",
  "text": "/zap what time is dinner?",
  "timestamp": "2026-12-08T22:15:04Z"
}
```

- `text` is the full message text, prefix included (for an image or video it is the caption).
- `sender` may be a LID (`…@lid`) in groups that use LID addressing.
- `timestamp` is RFC 3339, UTC.

Delivery is retried on network errors, 5xx, 408 and 429, up to 5 tries with backoff
2 s → 4 s → 8 s → 16 s. Other 4xx responses are not retried. Every failure is logged. The
webhook should answer quickly (2xx) and do the work asynchronously, then reply with
`POST /send` using `quote_id` = the payload's `id`.

## HTTP API

Bound to `listen` (default `127.0.0.1:8787`). All bodies are JSON; errors are
`{"error": "..."}`.

### `POST /send`

```json
{ "chat": "120363000000000000@g.us", "text": "Dinner is at 8.", "quote_id": "3EB0C767D26A1D8E6E2B" }
```

Sends `text` to `chat`, as a reply to `quote_id` when given, then clears the ⏳ reaction on the
quoted message. Returns `200 {"id": "<new message id>", "timestamp": "..."}`.

| Status | When                                                        |
| ------ | ----------------------------------------------------------- |
| 400    | Bad JSON, unknown field, missing `chat` or empty `text`.    |
| 403    | `chat` is not an active group. Nothing is sent.             |
| 404    | `quote_id` is not a stored message of that chat.            |
| 502    | WhatsApp refused or failed to send.                         |

### `GET /messages?chat=&since=&limit=`

Read-only context. Returns `{"messages": [...]}`, oldest first: the latest `limit` messages
newer than `since`.

- `chat`: a group JID; must be active (403 otherwise). Omit for all active groups.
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

### `GET /healthz`

`200 {"ok": true, "connected": true|false}`.

## Development

```sh
nix develop            # Go, gopls, markdownlint-cli2
go test ./...
go build ./...
nix build
```

The bridge logic (`internal/bridge`) talks to WhatsApp only through the `WAClient` interface,
so the handlers are tested with a fake client and never need a live connection.

| Path                | Contents                                              |
| ------------------- | ----------------------------------------------------- |
| `cmd/zap-bridge`    | CLI: `login`, `join`, `groups`, `run`.                |
| `internal/bridge`   | Group policy, filters, triggers, webhook, HTTP API.   |
| `internal/config`   | `config.toml` loading and validation.                 |
| `internal/store`    | `messages.db` (pure-Go SQLite).                       |
| `internal/wa`       | whatsmeow session and the `WAClient` adapter.         |
| `nix/`              | Package and the home-manager / NixOS modules.         |
