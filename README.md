# matterircd
<!-- TOC -->

- [matterircd](#matterircd)
    - [Compatibility](#compatibility)
    - [Features](#features)
    - [Binaries](#binaries)
    - [Building](#building)
    - [Config file](#config-file)
    - [Media server & attachments](#media-server--attachments)
    - [Usage](#usage)
        - [Mattermost user commands](#mattermost-user-commands)
        - [Slack user commands](#slack-user-commands)
        - [Matrix user commands](#matrix-user-commands)
        - [Microsoft Teams user commands](#microsoft-teams-user-commands)
        - [Google Chat user commands](#google-chat-user-commands)
        - [Rocket.Chat user commands](#rocketchat-user-commands)
        - [Signal user commands](#signal-user-commands)
        - [WhatsApp user commands](#whatsapp-user-commands)
        - [Mastodon user commands](#mastodon-user-commands)
    - [Docker](#docker)
    - [FreeBSD](#freebsd)
    - [Support/questions](#supportquestions)
    - [FAQ](#faq)
        - [Mattermost login with sso/gitlab](#mattermost-login-with-ssogitlab)
        - [Slack sso login / xoxc tokens](#slack-sso-login--xoxc-tokens)
    - [Guides](#guides)
    - [Related](#related)

<!-- /TOC -->

[![Join the IRC chat at https://web.libera.chat/gamja/?channels=#matterircd](https://img.shields.io/badge/IRC-matterircd-green.svg)](https://web.libera.chat/gamja/?channels=#matterircd)

Minimal IRC server which integrates with [Mattermost](https://www.mattermost.org), [Slack](https://www.slack.com), [\[matrix\]](https://matrix.org), [Microsoft Teams](https://teams.cloud.microsoft/), [Google Chat](https://chat.google.com/), [Rocket.Chat](https://rocket.chat/), [Signal](https://signal.org/), [WhatsApp](https://www.whatsapp.com/), and [mastodon](https://mastodon.social/).  
Tested on FreeBSD / Linux / Windows

## Compatibility

- matterircd works with Mattermost 10.x, 11.x, Slack, \[matrix\], Google Chat, Signal (opt-in build), and mastodon
- Microsoft Teams (EXPERIMENTAL), Rocket.Chat (EXPERIMENTAL), and WhatsApp (EXPERIMENTAL) support is also available

Master branch of matterircd should always work against latest STABLE Mattermost release.

TODO: Support for Telegram and Facebook Messenger.

## Features

- support direct messages / private channels / edited messages / deleted messages / reactions
- auto-join/leave to same channels as on Mattermost
- reconnects with backoff on Mattermost restarts
- support multiple users
- support channel/direct message backlog (messages when you're disconnected from IRC/Mattermost)
- search messages (/msg mattermost search query)
- scrollback support (/msg mattermost scrollback #channel limit)
- away support
- restrict to specified Mattermost instances
- set default team/server
- WHOIS, WHO, JOIN, LEAVE, NICK, LIST, ISON, PRIVMSG, MODE, TOPIC, LUSERS, AWAY, KICK, INVITE support
- support TLS (ssl)
- support unix sockets
- support LDAP logins (Mattermost Enterprise) (use your ldap account/pass to login)
- &users channel that contains members of all teams (if Mattermost is so configured) for easy messaging
- support for including/excluding channels from showing up in irc
- supports Mattermost roles (shows admins with @ status for now)
- gitlab auth hack by using mmtoken cookie (see <https://github.com/42wim/matterircd/issues/29>)
- Mattermost personal token support
- support multiline pasting
- prefixcontext option (see <https://github.com/42wim/matterircd/blob/master/PREFIXCONTEXT.md>)
  - threading support
  - reactions support
- built-in lazy HTTP(S) media server and `/msg <bridge> download` for E2EE/media attachments (Matrix E2EE, Signal, WhatsApp)
- ....

## Binaries

You can find the binaries [here](https://github.com/42wim/matterircd/releases/latest)

## Building

Go 1.26+ is required

```bash
go build -tags goolm -ldflags="-X main.githash=$(git describe --always --dirty --exclude '*')"
```

The `goolm` tag enables Matrix end-to-end encryption (using `mattn/go-sqlite3` when built with `CGO_ENABLED=1`, or pure-Go `ncruces/go-sqlite3` when built with `CGO_ENABLED=0`).

With encryption enabled, matterircd reports on login whether the session (device) is verified, and if not, how to verify it. Verify the session from the service bot with `VERIFY START`, accept it on your other device, then `VERIFY SAS`, compare the emoji and `VERIFY CONFIRM` (or `VERIFY MISMATCH`). Incoming requests are answered with `VERIFY ACCEPT` or `VERIFY CANCEL`. The request goes to all your other devices, not a selected one. To verify another user, use `VERIFY START <user>` (a direct message room with them is required), then continue with the same steps.

Or:

```bash
go install -tags goolm github.com/42wim/matterircd
```

You should now have matterircd binary in the bin directory:

```bash
$ ls ~/go/bin/
matterircd
```

## Config file

See [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example).  
Run with `matterircd --conf matterircd.toml`

## Media server & attachments

For bridges whose attachments are end-to-end encrypted or lack direct browser URLs (**Matrix E2EE**, **Signal**, and **WhatsApp**), `matterircd` includes an optional lazy HTTP(S) media server and an on-demand `/msg <bridge> download` command configured under `[media]` in `matterircd.toml`:

```toml
[media]
Enabled = true
Bind = "127.0.0.1:8080"
#BaseURL = "https://media.example.com"  # optional when behind a reverse proxy or Tailscale
Dir = "~/Downloads/matterircd"          # local directory for `/msg <bridge> download`
TTL = "24h"
MaxSize = "50MB"
#TLS = true                             # reuses top-level TLSCert/TLSKey (or <TLSDir>/cert.pem & key.pem) unless overridden below
#TLSCert = ""
#TLSKey = ""
```

- **Clickable links (`Enabled = true`):** Supported bridges emit clickable `[📥file: ...]` links backed by 192-bit random tokens (`/media/<token>/<filename>`). Payloads are fetched and decrypted **lazily on click**, served from a bounded in-memory LRU cache (`MaxCacheEntries`, `MaxCacheBytes`), and never written to `Dir`. Tokens expire after `TTL` (or earlier for disappearing messages) and are revoked immediately on logout or message deletion.
- **On-demand local downloads (`Dir` set, works even when `Enabled = false`):**
  ```
  /msg <bridge> download <msgID>              # list attachments on a message
  /msg <bridge> download <msgID> <index|all>  # download & decrypt attachment(s) into [media].Dir (mode 0600)
  ```
  Also works via `/msg service download ...`.
- **Security notes:** Keep `Bind` on loopback (`127.0.0.1:8080`) or a private VPN/Tailscale interface unless fronted by a reverse proxy. Safe inline types (raster images, audio, video, PDF) render directly in the browser with `X-Content-Type-Options: nosniff` and restrictive CSP headers; active/scriptable types (HTML, SVG, etc.) are forced to download via `Content-Disposition: attachment` and `Content-Security-Policy: default-src 'none'; frame-ancestors 'none'; sandbox`.

## Usage

```bash
Usage of ./matterircd:
      --bind string                      interface:port to bind to, or a path to bind to a Unix socket. (default "127.0.0.1:6667")
      --conf string                      config file (default "matterircd.toml")
      --debug                            enable debug logging
      --profilingbind string             interface:port to bind the profiling server to. (default "127.0.0.1:6060")
      --redact-logs string[="content"]   redact sensitive content in logs: off, content, users, or all (bare --redact-logs defaults to content) (default "off")
      --tlsbind string                   interface:port to bind to. (e.g 127.0.0.1:6697)
      --tlsdir string                    directory to look for key.pem and cert.pem. (default ".")
      --version                          show version
```

Matterircd will listen by default on localhost port 6667.
Connect with your favorite irc-client to localhost:6667

For TLS support you'll need to generate certificates.  
You can use this program [generate_cert.go](https://golang.org/src/crypto/tls/generate_cert.go) to generate key.pem and cert.pem

### Generic `service` user

Once logged in, the commands below can also be sent to `service`, which hands them to whichever bridge (Mattermost, Slack, Matrix, Microsoft Teams, Google Chat, Rocket.Chat, Signal, WhatsApp or Mastodon) is logged in, e.g. `/msg service search 10 query` or `/msg service scrollback #bugs 100`.

Only the service of the logged in bridge is available; `/msg` to the others (e.g. `/msg mattermost ...` while connected to Slack) gets *No such nick/channel*. Logging in still has to go through the bridge's own service as `service` can't tell which one you want, e.g. `/msg slack login ...`.

### Mattermost user commands

Login with user/pass

```
/msg mattermost login <server> <team> <username/email> <password>
```

Login with personal token

```
/msg mattermost login <server> <team> <username/email> token=<yourpersonaltoken>
```

Login with MFA token

```
/msg mattermost login <server> <team> <username/email> <password> MFAToken=<mfatoken>
```

Search
```
/msg mattermost search query
/msg mattermost search 10 query
```
Search modifiers are also supported, see https://docs.mattermost.com/collaborate/search-for-messages.html#search-modifiers.
```
/msg mattermost search 10 some-string from: hloeung after: 2023-09-27 in: matterircd
```

Scrollback
```
/msg mattermost scrollback #<channel>|<user>|<post/thread ID> <limit>
```
e.g. `/msg mattermost scrollback #bugs 100` shows the last 100 messages of *#bugs*
e.g. `/msg mattermost scrollback zdofdf1nctgsj87xgt6oco1a3w 0` shows all messages from the thread with root/parent *zdofdf1nctgsj87xgt6oco1a3w*

Mark messages in a channel/from a user as read (when DisableAutoView is set).
```
/msg mattermost updatelastviewed <channel>
/msg mattermost updatelastviewed <username>
```

Part/leave
```
/msg mattermost part #mychannel
```

### Slack user commands

If you still have a legacy Slack token (`xoxp-...`, previously from <https://api.slack.com/custom-integrations/legacy-tokens>), you can log in directly with it:

```
/msg slack login <token>
```

Otherwise, use browser session credentials (`xoxc-` token + `d` cookie — see [Slack sso login / xoxc tokens](#slack-sso-login--xoxc-tokens) below, noting the required trailing `;`):

```
/msg slack login xoxc-XXXX|d=xoxd-XXXX;
```

Or use team/login/pass to login
```
/msg slack login <team> <login> <password>
```
After login it'll show you a token you can use for the token login

## Docker

A docker image for easily setting up and running matterircd on a server is available at [docker hub](https://hub.docker.com/r/42wim/matterircd/).

Run the irc server on port 6667. You'll need to specify -bind 0.0.0.0:6667 otherwise it only listens on 127.0.0.1 in the container.

```
docker run -p 6667:6667 42wim/matterircd:latest --bind 0.0.0.0:6667
```

Now you can connect with your IRC client to port 6667 on your docker host.

### Matrix user commands

Login

```
/msg matrix login <server> <login> <pass>
```

or with an existing access token (it cannot be renewed once it expires)

```
/msg matrix login <server> <token>
```

Room invitations are shown as an IRC `INVITE` with a message from the `matrix` user. Accept one with the `/join` it names, e.g. `/join #!roomid:example.org`.

Settings are in the `[matrix]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example)

### Microsoft Teams user commands

(EXPERIMENTAL, work in progress)

Supports both Work/School (Entra ID) and Personal (MSA / Consumer Teams) accounts.

#### 1. Interactive OAuth2 Device Code login

`matterircd` sends the verification URL and code via IRC `NOTICE` and waits until browser sign-in completes:

```
/msg msteams login [work|personal|<tenant>]
```

#### 2. Token / `TokenSaveFile` login (recommended for long browser tokens)

You can log in with an OAuth2 refresh token or browser-extracted `skypetoken`:

```
/msg msteams login refresh <refresh_token> [work|personal|<tenant>]
/msg msteams login token <skypetoken> [chat_service_url]
```

Because `skypetoken_asm` JWTs are often longer than IRC's 512-byte line limit (and may be truncated by clients such as `irssi`), you can instead configure `TokenSaveFile` under `[msteams]` in `matterircd.toml` and write a `0600` JSON file:

```json
{
  "account_type": "personal",
  "skype_token": "<skypetoken_asm value>"
}
```

To extract `skypetoken_asm` from your browser:
- Sign in to `https://teams.live.com` (Personal) or `https://teams.cloud.microsoft` (Work/School).
- Open DevTools -> **Application** (Chrome/Edge) or **Storage** (Firefox) -> **Cookies** -> copy the value of `skypetoken_asm`.
- Note: a standalone `skypetoken_asm` expires after ~24 hours; OAuth2 refresh tokens (when obtained via device-code login) auto-refresh and persist rotated tokens to `TokenSaveFile`.

#### 3. Auto-login via IRC `PASS`

To connect automatically without typing `/msg msteams login` every time, pass `msteams [work|personal|<tenant>]` as your IRC server password (e.g. `password = "msteams personal";` in `irssi`).

Settings are in the `[msteams]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example).

### Google Chat user commands

Supports both Google Workspace (`work`) and personal `@gmail.com` (`personal`) accounts, including modern inline-threaded Spaces, 1:1 DMs, and Group DMs.

#### 1. `TokenSaveFile` login (recommended)

Google Chat authenticates using browser session cookies from `https://chat.google.com` (`SID`, `HSID`, `SSID`, `OSID`, `SAPISID`, and optionally `COMPASS`; include `__Secure-1PSID`, `__Secure-3PSID`, `__Secure-1PSIDTS`, and `__Secure-3PSIDTS`—or paste the full `Cookie:` header—for automatic background cookie rotation). Because full Google cookie headers often exceed IRC's 512-byte line limit, configure `TokenSaveFile` under `[googlechat]` in `matterircd.toml` and write a `0600` JSON file (or paste a browser DevTools cookie JSON export or raw `Cookie:` header directly):

```json
{
  "account_type": "auto",
  "auth_user": 0,
  "cookies": {
    "SID": "...",
    "HSID": "...",
    "SSID": "...",
    "APISID": "...",
    "SAPISID": "...",
    "OSID": "...",
    "COMPASS": "dynamite=..."
  }
}
```

Then log in via:

```
/msg googlechat login [work|personal|<authuser>]
```

To extract cookies from your browser:
- Sign in to `https://chat.google.com` (Firefox or Chromium without Chrome's Device Bound Session Credentials is recommended if sessions expire frequently).
- Open DevTools -> **Network** -> select any request to `chat.google.com` -> copy the `Cookie` header (or export cookies for `chat.google.com` / `.google.com` via Storage/Application).
- If you are signed into multiple Google accounts in the same browser session, set `AuthUser = 1` (matching `/u/1/` in the URL) or pass the index on login (`/msg googlechat login 1`).
- `matterircd` automatically refreshes the `X-Framework-Xsrf-Token` and persists rotated session cookies back to `TokenSaveFile`.

#### 2. Inline cookie login

```
/msg googlechat login cookie "SID=...; HSID=...; SSID=...; OSID=...; SAPISID=..." [work|personal]
```

#### 3. Auto-login via IRC `PASS`

To connect automatically without typing `/msg googlechat login` every time, pass `googlechat [work|personal|<authuser>]` as your IRC server password (e.g. `password = "googlechat work";` in `irssi`).

Settings are in the `[googlechat]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example).

### Rocket.Chat user commands

(EXPERIMENTAL, work in progress)

Login with user/pass (with optional 2FA code):

```
/msg rocketchat login <server> <user> <pass> [2fa=<code>]
```

Or with a personal access token (`<userId>:<authToken>`):

```
/msg rocketchat login <server> token=<userId>:<authToken>
```

Settings are in the `[rocketchat]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example)

### Signal user commands

(opt-in build)

Signal support is disabled in default pure-Go builds. To enable it, build `libsignal_ffi.a` once per pinned `libsignal` version (requires Rust/`cargo`, `protobuf-compiler`, `cmake`, `clang`, `libclang-dev`, `g++`, `zlib1g-dev`) and compile with `-tags signal`:

```bash
make libsignal
make build-signal
```

> **Note:** Binaries compiled with `-tags signal` link against `go.mau.fi/mautrix-signal` and `signalapp/libsignal` (AGPL-3.0).

#### 1. Link your Signal mobile device (one-time)

```
/msg signal link [device_name]
```

`matterircd` sends a server `NOTICE` containing a `sgnl://linkdevice?...` URI. Render it as a QR code in a terminal (e.g. `qrencode -t ansiutf8 'sgnl://linkdevice?...'`) and scan it from your phone via **Signal → Settings → Linked Devices → Link New Device**. Once linked, `matterircd` generates and returns a per-account login password (stored as a salted PBKDF2-SHA256 hash inside `StateSaveFile`) that is required for future logins to that account. Multiple users can link and stay logged in simultaneously against the same `StateSaveFile` (each passing their own `<password>` and `<account>`).

#### 2. Login

```
/msg signal login <password> [account]
```

Once linked, subsequent reconnects only require `/msg signal login <password> [account]` (or `PASS signal <password> [account]` for auto-login; `[account]` is optional when only one device is linked). Setting `PartFake = true` under `[signal]` is recommended so `/part` closes a channel locally without leaving the Signal group.

Supported features include 1:1 DMs, Note-to-Self, Groups v2 (create, topic/description, invite, kick, leave, admin `@` prefix, dynamic membership/topic updates), native quoted replies, edits, remote deletes, reactions, bidirectional UTF-16 mentions and text formatting, typing indicators, attachments (metadata-only by default, or clickable links and `/msg signal download` when `[media]` is configured), and in-memory `SCROLLBACK`/`REPLAY`/`SEARCH`/`DETAILS`/`SUMMARIZE` with disappearing-message TTL eviction.

Settings are in the `[signal]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example).

### WhatsApp user commands

(EXPERIMENTAL)

WhatsApp support is built into default pure-Go builds (no extra build tags required).

#### 1. Link your WhatsApp mobile device (one-time)

Link via QR code:

```
/msg whatsapp link [device_name]
```

Or link via an 8-character pairing code (no QR scanner required):

```
/msg whatsapp link phone <+E164> [device_name]
```

For QR linking, `matterircd` sends a server `NOTICE` containing the pairing string; render it as a QR code in a terminal (e.g. `qrencode -t ansiutf8 '<qr_string>'`) and scan it from your phone via **WhatsApp → Settings → Linked Devices → Link a Device**. For phone-number linking, enter the returned 8-character code in **WhatsApp → Settings → Linked Devices → Link a Device → Link with phone number instead**. Once linked, `matterircd` generates and returns a per-account login password (stored as a salted PBKDF2-SHA256 hash inside `StateSaveFile`) that is required for future logins to that account. Multiple users can link and stay logged in simultaneously against the same `StateSaveFile` (each passing their own `<password>` and `<account>`).

#### 2. Login

```
/msg whatsapp login <password> [account]
```

Once linked, subsequent reconnects only require `/msg whatsapp login <password> [account]` (or `PASS whatsapp <password> [account]` for auto-login; `[account]` is optional when only one device is linked). Setting `PartFake = true` under `[whatsapp]` is recommended so `/part` closes a channel locally without leaving the WhatsApp group.

Supported features include 1:1 DMs, Message Yourself, groups (create, topic/description, invite, kick, leave, admin `@` prefix, dynamic membership/topic updates), native quoted replies, edits, remote deletes, reactions, bidirectional mentions and text formatting, bidirectional typing indicators, attachments (metadata-only by default, or clickable links and `/msg whatsapp download` when `[media]` is configured), and in-memory `SCROLLBACK`/`REPLAY`/`SEARCH`/`DETAILS`/`SUMMARIZE` with disappearing-message TTL eviction.

Settings are in the `[whatsapp]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example).

### Mastodon user commands

(still WIP)

Configure your mastodon settings  
See the `[mastodon]` section in [matterircd.toml.example](https://github.com/42wim/matterircd/blob/master/matterircd.toml.example)

Example `matterircd.toml`:

```toml
[mastodon]
DefaultServer = "https://hachyderm.io"
IncludeConfig = "~/.local/share/matterircd/mastodon.toml"
```

And in `~/.local/share/matterircd/mastodon.toml` (mode `0600`):

```toml
ClientID = "<REDACTED>"
ClientSecret = "<REDACTED>"
AccessToken = "<REDACTED>"
```

Login (or set IRC server password to `mastodon` for auto-login):

```
/msg mastodon login
```

You'll see your timeline in #mastodon (automatically joined to that channel)

## FreeBSD

Install the port.
```
# pkg install matterircd
```
Or with a local ports tree.
```
$ cd /usr/ports/net-im/matterircd
# make install clean
```

Enable the service.
```
echo "matterircd_enable="YES" >> /etc/rc.conf
```
Copy the default configuration and modify to your needs.
```
# cp /usr/local/etc/matterircd/matterircd.toml.sample /usr/local/etc/matterircd/matterircd.toml
```
Start the service.
```
# service matterircd start
```

## Support/questions

We're also on the `#matterircd` channel on irc.libera.chat

## FAQ

### can I use matterircd for multiple Mattermost or Slack servers?

Yes, but not in the same connection (would cause problems with channel/user name conflicts).  
matterircd supports multiple users, so you can configure your IRC client to have multiple networks that all connect to the same matterircd server.

### mattermost login with sso/gitlab

You'll need to get the `MMAUTHTOKEN` from your cookies, login via the browser first.  
Then in chrome run F12 - application - Storage/cookies - select your mattermostdomain and fetch the `MMAUTHTOKEN`

Now login with `/msg mattermost login <username> MMAUTHTOKEN=<mytoken>`  
(if this doesn't work, try `/msg mattermost login <username> token=<mytoken>`)

See <https://github.com/42wim/matterircd/issues/29> for more information

Also see [#98](https://github.com/42wim/matterircd/issues/98#issuecomment-307308876) for a script that fetches it for you.

### slack sso login / xoxc tokens

Taken from: <https://github.com/insomniacslk/irc-slack>

Since legacy `xoxp-` tokens are deprecated, you can use your browser session's `xoxc-` token and `d` (`xoxd-...`) cookie:

1. Log into your Slack workspace in a browser (`https://app.slack.com/client/...`) and open Developer Tools (`F12`).
2. **Get the `xoxc-` token** using either method:
   - **Console**: Run the following in the DevTools **Console** tab and copy your workspace's `token` (`xoxc-...`):
     ```js
     Object.values(JSON.parse(localStorage.localConfig_v2).teams).map(t => ({name: t.name, token: t.token}))
     ```
   - **Network tab**: Open the **Network** tab, filter for `api/`, trigger an action or reload, click a request to `slack.com/api/...`, and copy the `token` (`xoxc-...`) from the request payload/form data.
3. **Get the `d` cookie (`xoxd-...`)**:
   - Open DevTools → **Application** (Chrome/Edge) or **Storage** (Firefox) → **Cookies** → `https://app.slack.com` (or `.slack.com`).
   - Copy the value of the cookie named `d` (it starts with `xoxd-`). Keep any URL encoding (such as `%2B`, `%2F`, `%3D`) as-is—do not decode it.
4. **Log in via IRC**:
   Concatenate the `xoxc-` token and `d=` cookie with `|`. **You MUST include the trailing semicolon `;` at the end**, otherwise login will fail with `auth cookie must have the format 'd=XXX;'`:

   ```
   /msg slack login xoxc-XXXX|d=xoxd-XXXX;
   ```

   Keep that browser session signed in (closing the tab is fine, but clicking "Sign out" in the browser will invalidate the token and cookie).

## Guides

Here are some external guides and documentation that might help you get up and
running more quickly:

- [Breaking out of the Slack walled garden](https://purpleidea.com/blog/2018/06/22/breaking-out-of-the-slack-walled-garden/)

## Contributors

[![Contributors](https://contrib.rocks/image?repo=42wim/matterircd)](https://github.com/42wim/matterircd/graphs/contributors)

## Related

- [matterclient](https://github.com/matterbridge/matterclient) - Minimal library used to interact with the Mattermost chat server.
- [matterircd-complete](https://github.com/hloeung/matterircd-complete) - better irssi/mattermost/matterircd integration.
