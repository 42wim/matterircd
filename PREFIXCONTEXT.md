<!-- TOC -->

- [prefixcontext](#prefixcontext)
    - [configuration options](#configuration-options)
    - [view edit/delete of other users](#view-editdelete-of-other-users)
    - [view reactions](#view-reactions)
    - [view threads](#view-threads)
    - [reply to threads](#reply-to-threads)
    - [quote in reply](#quote-in-reply)
    - [modify/delete your own messages](#modifydelete-your-own-messages)
    - [add/remove reactions to messages/posts from other users](#addremove-reactions-to-messagesposts-from-other-users)

<!-- /TOC -->

# prefixcontext

When `PrefixContext = true` (or `SuffixContext = true`) is enabled, each message is tagged with its native bridge message/thread ID (`[@@<id>]`).

This lets you see which message was edited, deleted, reacted to, or replied to, and reference messages directly from IRC across supported bridges (Mattermost, Matrix, Slack, Google Chat, Microsoft Teams, Rocket.Chat, Signal, and WhatsApp).

The examples below assume `ShortenThreadID = 5` for readability. With the default `ShortenThreadID = 0`, full native bridge IDs are displayed. For Matrix, the leading `$` event ID prefix is stripped on display and transparently restored on input.

## configuration options

These options can be configured under `[bridge]` (or `[common]`) for all bridges and overridden per protocol section in `matterircd.toml` (top-level `ShortenThreadID`, `HideThreadIDPrefix`, and `ThreadContextColor` are still accepted with a deprecation warning):

- `PrefixContext = true`: Prefix each message with `[@@<id>]` (default `false`).
- `SuffixContext = true`: Append `[@@<id>]` to the end of each message instead of prefixing it (default `false`).
- `ThreadContext = "+post"` (or `"mattermost+post"`, `"matrix+post"`, etc.): On thread replies, display both the parent thread ID and the reply's own post ID (`[->@@<thread_id>,@@<post_id>]`, or `[↪@@<thread_id>,@@<post_id>]` when `Unicode = true`). Without `+post`, replies display only the parent thread ID (`[->@@<thread_id>]`).
- `ShortenThreadID = 5`: Shorten displayed IDs to at least `N` characters (minimum `2`), automatically extending when another seen ID in the channel shares the same prefix. Appends `…` when `Unicode = true` (e.g. `[@@t3rot…]`), or displays the bare prefix when `Unicode = false` (e.g. `[@@t3rot]`). Shortened IDs (with or without `…`) are resolved back to full IDs on input via an in-memory and BoltDB prefix index. Default `0` (full IDs).
- `HideThreadIDPrefix = true`: Omit the leading `@@` inside displayed tags (e.g. `[t3rot]` / `[t3rot…]` instead of `[@@t3rot]` / `[@@t3rot…]`, default `false`).
- `ThreadContextColor`: Deterministically colorize thread context tags using the IRC 99-color palette (`"off"` by default, or `"dark"`, `"light"`, `"auto"` / `"on"`) so replies in the same thread share a consistent color across IRC clients.
- `ReplyPrefix`: Override the reply prefix glyph shown inside thread context tags (defaults to `"->"`, or `"↪"` when `Unicode = true`).
- `ShowContextMulti = true`: Show context for multi-line messages only at the end (default `false`).

## view edit/delete of other users

```irc
23:42 <@wim> [@@a1b2c] x
23:42 <@wim> [@@d4e5f] blah
23:42 <@wim> [@@d4e5f] blah blah (edited)
23:42 <@wim> [@@g7h8i] test
23:42 <@wim> [@@j0k1l] more
23:42 <@wim> [@@a1b2c] x (deleted)
```

In the messages above you can see that `@@d4e5f` has been edited, and `@@a1b2c` has been deleted.

## view reactions

You can also see reactions added or removed on specific messages:

```irc
01:20 <@wim> [@@m3n4o] test
01:20 <@wim> [@@p6q7r] another message
01:20 <@wim> [@@s9t0u] something else
01:20 <@wim> [@@p6q7r] added reaction: sunglasses
01:21 <@wim> [@@p6q7r] added reaction: money_mouth_face
01:21 <@wim> [@@m3n4o] added reaction: rofl
01:21 <@wim> [@@m3n4o] removed reaction: rofl
```

## view threads

You can see which thread a reply belongs to (`[->@@<thread_id>]`, or `[->@@<thread_id>,@@<post_id>]` when `ThreadContext` ends with `+post`):

```irc
19:58 <@wim> [@@a1b2c] normal message
19:58 <@wim> [@@d4e5f] another one
19:58 <@wim> [->@@a1b2c,@@g7h8i] in a thread
19:58 <@wim> [->@@a1b2c,@@j0k1l] another message in same thread
19:58 <@wim> [@@m3n4o] normal message
19:59 <@wim> [->@@d4e5f,@@p6q7r] new thread
19:59 <@wim> [@@d4e5f] another one changes (edited)
20:00 <@wim> [->@@a1b2c,@@j0k1l] another message in same thread (deleted)
20:01 <@wim> [@@d4e5f] added reaction: money_mouth_face
```

## reply to threads

With `@@<id>` you can reply to a message and it will be threaded on the bridge:

```irc
21:55 <wim> [@@a1b2c] abc
21:56 <wim> [@@d4e5f] def
21:56 <wim> [->@@d4e5f,@@g7h8i] lala
21:56 <wimtest> @@a1b2c xyz
```

## quote in reply

You can quote an existing message and include your reply underneath it using a unified `>` quote prefix:

- `>@@<id> <message>` — always posts the quote as a top-level (unthreaded) message in the channel or DM.
- `@@<id> >@ <message>` — quotes `<id>` and posts according to the bridge's `QuoteThreaded` setting.
- `@@<thread_id> >@@<post_id> <message>` — replies inside `<thread_id>` while quoting `<post_id>` (can reference a different message or thread).

All forms support `!!` (the last message you sent), `!$` (the last message received from another user), full native bridge message IDs, and shortened IDs (when `ShortenThreadID` is enabled).

For Markdown-quoted bridges (Mattermost and Slack), you can optionally limit how much of the original message is quoted by placing `<N><L|W|C>` (case-insensitive, `N >= 1`) immediately after `>`:

- `L` / `l`: first `N` lines (e.g. `>5l@@a1b2c msg`, `@@a1b2c >5l@ msg`, `@@a1b2c >5l@@d4e5f msg`)
- `W` / `w`: first `N` words (e.g. `>6w@@a1b2c msg`, `@@a1b2c >6w@ msg`)
- `C` / `c`: first `N` bytes, extending to the next word boundary so words/emojis are not split mid-word (e.g. `>10c@@a1b2c msg`, `@@a1b2c >10c@ msg`)

When truncated, an ellipsis (`...`, or `…` when `Unicode = true`) is appended. Bridges with native quote cards (Google Chat, Matrix, Microsoft Teams, Rocket.Chat, Signal, and WhatsApp) ignore the length modifier and send their native quote attachment instead.

```irc
21:55 <wim> [@@a1b2c] Original message content here
21:56 <wimtest> @@a1b2c >@ My message follows it
21:57 <wimtest> >@@a1b2c Quoting this back into the main channel
21:58 <wimtest> >5l@@a1b2c Quoting only the first 5 lines
21:59 <wimtest> @@a1b2c >6w@@d4e5f Replying in thread a1b2c while quoting 6 words of d4e5f
22:00 <wimtest> @@!! >@ Following up on my last message
```

On Markdown-quoted bridges (Mattermost and Slack), this sends a blockquote followed by your message:

```markdown
> **wim** wrote:
> Original message content here

My message follows it
```

Per-bridge configuration options in `matterircd.toml`:

- `QuoteThreaded`: Controls whether `@@<id> >@ <message>` replies inside the original message's thread (defaults to `true`, except `googlechat` which defaults to `false`). `>@@<id> <message>` always sends unthreaded, and `@@<thread_id> >@@<post_id> <message>` always replies inside `<thread_id>`.
- `QuoteAuthor`: Controls author attribution in Markdown quotes (Mattermost and Slack): `"displayname"` (default), `"nick"`, or `"off"` / `"none"` to omit the author header. Ignored by bridges that send native quote cards (Google Chat, Matrix, Microsoft Teams, Rocket.Chat, Signal, and WhatsApp).

## modify/delete your own messages

With `s/<id>/<newtext>` you can replace one of your messages with new content (you can inspect your recent sent message IDs with `/msg <service> LASTSENT`).

To delete a message, leave `<newtext>` empty: `s/<id>/`.

```irc
23:25 <@wim> [@@a1b2c] hi
23:25 <@wim> [@@d4e5f] something
23:25 < wimirc> hllo how are you
23:25 < wimirc> s/g7h8i/hello how are you
23:25 <@wim> [@@j0k1l] fine
```

You can also modify or delete the last message you sent without looking up its ID using `s//` or `s/!!/`:

```irc
23:25 <@wim> [@@a1b2c] hi
23:25 <@wim> [@@d4e5f] something
23:25 < wimirc> hllo how are you
23:25 < wimirc> s//hello how are you
23:25 < wimirc> s/!!/hello, how are you?
23:25 <@wim> [@@j0k1l] fine
23:25 < wimirc> good
23:25 < wimirc> s//
```

Or reply to the last message you sent (`!!`) or the last message received from another user (`!$`). Note that in busy channels, a new message arriving while you are typing updates `!$`, so prefer an explicit `@@<id>` when multiple conversations are active.

```irc
23:25 <@wim> [@@a1b2c] hi
23:25 <@wim> [@@d4e5f] something
23:25 < wimirc> hello
23:25 < wimirc> @@!! how are you?
23:25 <@wim> [->@@g7h8i,@@j0k1l] good
23:26 < wimirc> @@!$ glad to hear it!
23:26 < wimirc> @@!$ +:thumbsup:
```

## add/remove reactions to messages/posts from other users

To add a reaction to a message/post, use `@@<id> +:<reaction>:`:

```irc
23:25 <@wim> [@@a1b2c] hi
23:25 < wimirc> hello how are you
23:25 <@wim> [@@g7h8i] fine
23:25 < wimirc> @@g7h8i +:thumbsup:
23:25 < wimirc> added reaction: thumbsup
```

You can also remove reactions with `-:<reaction>:`:

```irc
23:25 <@wim> [@@a1b2c] hi
23:25 < wimirc> hello how are you
23:25 <@wim> [@@g7h8i] fine
23:25 < wimirc> @@g7h8i +:thumbsup:
23:25 < wimirc> added reaction: thumbsup
23:25 < wimirc> @@g7h8i -:thumbsup:
23:25 < wimirc> removed reaction: thumbsup
```
