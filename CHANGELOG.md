# v0.37.0

## New features

- signal: Add EXPERIMENTAL support for Signal bridge (`-tags signal` opt-in build) (#1210, #1211)
  - Support QR-code secondary-device linking (`/msg signal link`), per-account password protection, `PASS signal` auto-login, DMs, and Note-to-Self (#1211, #1220)
  - Support quotes, edits, deletes, reactions, mentions, outbound Markdown-to-TextStyles formatting, and edit/delete echo (#1212, #1222, #1230)
  - Support Groups v2 management, dynamic state sync, in-memory history, typing indicators, richer WHOIS metadata (`UserDetailer`), and API logging with HTTP 429/5xx retries (#1213, #1214, #1215, #1217, #1218, #1219, #1221, #1223, #1256)
- whatsapp: Add EXPERIMENTAL support for WhatsApp bridge (#1224)
  - Support QR-code linking, `PASS whatsapp` auto-login, quotes, edits, deletes, reactions, mentions, formatting, and edit/delete echo (#1224, #1226, #1230)
  - Support group management, admin prefixes, dynamic state sync, full-sync contact hydration, in-memory history, bidirectional typing indicators, WHOIS profile photos, and documentation (#1227, #1228, #1229, #1233, #1306)
- general: Replace legacy 3-hex message/thread counters with server-side `ShortenThreadID` using a BoltDB prefix index (#1243)
- general: Add `HideThreadIDPrefix` option to omit `@@` in displayed thread/post context tags (#1244)
- general: Unify terminal `ErrAuthExpired` handling across bridges and surface auth expiry as a SERVER NOTICE (#1207, #1216, #1287, #1289)

## Enhancement

- general: Optimize incoming and outgoing message hot paths, reduce allocations and lock contention, and cache Chroma lexers/themes across core and bridges (#1195, #1235, #1261, #1267, #1268, #1269, #1270, #1271, #1272)
- general: Resolve WHOIS metadata (`UserDetails`), user timezones, and custom statuses on demand, and add WHOIS profile photo URLs for WhatsApp, Microsoft Teams, and Mastodon (#1233, #1262, #1264, #1265)
- general: Trim redundant login and startup sync API calls across Mattermost, Matrix, Rocket.Chat, Slack, and Microsoft Teams (#1273, #1274, #1275)
- general: Optimize `ShortenThreadID` prefix lookups with an in-memory prefix index, BoltDB Bloom filter, and reduced pruning (#1266)
- general: Coalesce BoltDB `saveLastViewedAt` writes, eliminate idle timer wakeups, and skip unchanged event-time writes (#1200, #1259)
- general: Refactor bridge registration and shared abstractions to simplify adding new chat bridges (#1209)
- general: Update AI thinking configuration — migrate Claude from `budget_tokens` to adaptive thinking and effort, and replace Gemini `thinkingBudget` with `thinkingLevel` (#1248, #1249)
- general: Improve Markdown and ASCII grid table formatting (titled top borders, unrecognized code-block lexers, Chroma v2 lexer aliases, column-0 headings/lists, diff markers, and blank-line blockquote prefixes) (#1237, #1238, #1239, #1240, #1254)
- general: Update dependencies and security bumps (Go 1.26.10, `mautrix` v0.33.0, `bbolt`, `asn1-ber`), strip symbols/DWARF in `Makefile`, and enable `-trimpath` in goreleaser (#1199, #1208, #1245)
- general: Reduce block and mutex profile sampling overhead when profiling is enabled and harden `profiling-capture` (#1260, #1277, #1282)
- general: Update thread/prefix context documentation for native and shortened IDs and rename `changelog.md` to `CHANGELOG.md` (#1308)
- irc: Add async outbound IRC `writeLoop` with bounded queue, buffered zero-allocation write coalescing, atomic multi-line writes, and wedged-client disconnect (#1202, #1205, #1206, #1263)
- irc: Gate live events during history replay, deduplicate replayed post IDs, and serialize channel `PART` and `TOPIC` with `joinMu` (#1203, #1204)
- irc: Improve IRC protocol fidelity, numeric replies (`RPL_UMODEIS`, `RPL_LIST`, `CAP`), wire sanitization, and O(1) `HasUser` lookups (#1232, #1235)
- irc: Remove 500ms channel-sync login sleep and slim per-connection and ghost `User` memory (#1276)
- irc: Emit own remote status NOTICE on connect and reconnect, deferred after user load and colorized (#1242, #1246)
- irc: Highlight edited and deleted posts when `HighlightRepliedThreads` is enabled (#1236)
- irc: Display resolved DM/GM names in sync and replay logs (#1255)
- googlechat, rocketchat: Eliminate Rocket.Chat `cloneUser` allocation churn and Google Chat `/mole/world` HTML heap retention (#1311)
- mastodon: Support `PASS mastodon` auto-login and update Mastodon config examples to PascalCase keys (#1307)
- matrix: Strip and transparently restore Matrix `$` event ID prefix across display and input commands (#1251)
- matrix: Mark Matrix users online on connect/reconnect and recover from idle unavailable state (#1258)
- mattermost: Enforce per-channel commit ordering in `handleWsActionPost` (#1201)
- msteams: Use `msteamsclient` `GetMessagesWithStatus` for message retrieval (#1280)

## Bugfix

- general: Fix config reload races, AI prompt injection, Markdown/topic formatter DoS paths, and cache/DST edge cases (#1279, #1281, #1295, #1299, #1303)
- general: Update vendored `matterbridge/*` clients with pre-release audit fixes and regression tests (#1289, #1293, #1297, #1301, #1305)
- irc: Fix long-lived session memory leaks, locking races, teardown hygiene, and login/logout/bridge-switch lifecycle bugs (#1231, #1284, #1285, #1292, #1294)
- irc: Fix replay gate cursor staging, teardown, and channel add handling (#1241)
- irc: Fix 1:1 DM replay header NOTICE routing by sending it from the DM peer (#1310)
- irc: Fix panics, credential leaks, ghost split-brain/sweep races, replay cursor bugs, CTCP ACTION framing, and wire protocol edge cases (#1279, #1298, #1302, #1303)
- irc: Fix short-ID prefix gating, `SUMMARIZE` DM lookup priority, Mattermost `DETAILS`/`SCROLLBACK` shortened post IDs, and `s//` modify parsing (#1283, #1285)
- irc: Initialize default logger and ignore nil in `SetLogger` (#1247)
- googlechat, mastodon, matrix, msteams, slack: Fix Mastodon/Slack streaming and routing bugs and Matrix/Teams/Google Chat audit issues (#1296, #1300)
- matrix: Stop reactive anti-idle presence ping-pong with idle Matrix clients (#1313)
- mattermost: Deduplicate attachment fields split by Markdown links and fix streaming, routing, and race bugs (#1253, #1300, #1304)
- rocketchat: Fix self-DM leak, reconnect double-sync, 0-message replay reports, and spurious old thread-root replays (#1296, #1312)
- signal: Fix `SendTyping` target resolution (skip Note-to-Self), concurrency/UTF-8 bugs, dropped group renames, and audit issues (#1225, #1290, #1292, #1304)
- whatsapp: Fix WhatsApp `IncludeConfig`, example config, and audit race/quote issues (#1291, #1304)

# v0.36.0

## New features

- googlechat: Add EXPERIMENTAL support for Google Chat bridge (#1110, #1111)
  - Support spaces, group chats, DMs, quoted replies, outgoing rich formatting, @nick mentions, emoji aliases, and Mattermost-style forwarded previews (#1112, #1113, #1114, #1117, #1125, #1155)
  - Support server-side search, WebChannel event cataloging, HTTP/2 transport isolation, reconnect replay, and WHOIS last activity / last online status (#1119, #1120, #1122, #1133)
  - Ignore deleted users in &users, channel members, search, and presence, and handle Space system messages (#1115, #1118)
- msteams: Add EXPERIMENTAL support for Microsoft Teams bridge (#1101, #1103)
  - Support compact Feistel IDs, threads, actions, reactions, DM scrollback/replay, reconnect replay, and incoming Teams mentions (#1104, #1134, #1154)
  - Support fresh presence, custom status expiry, last online, timezone/location, channel admin prefixes, and external/federated DM peer resolution (#1105, #1106, #1107, #1108, #1123, #1136, #1150, #1163)
- rocketchat: Add EXPERIMENTAL support for Rocket.Chat bridge via rocketchatclient (#1069, #1095, #1096, #1097, #1098)
  - Support native thread IDs, messaging, member sync, room management, reconnect gap sync, history, replay, mentions, files, read receipts, typing, attachments, and status sync (#1095, #1096, #1097, #1098)
  - Support WHOIS last activity, last online, and local time, room member caching, background user prefetch with pagination/cap, and skipping archived rooms (#1099, #1100, #1124, #1156, #1171)
- general: Add quote-in-reply support (`>@` / `>@@`) with `L`/`W`/`C` length limits and native `QuoteSender` across Google Chat, Matrix, Microsoft Teams, and Rocket.Chat (#1116, #1117, #1126, #1127)
- general: Add `PERMALINK` service command and Mattermost/Matrix `PostURL` support (#1142)
- general: Add `HighlightRepliedThreads` option to auto-highlight replies in participated threads (#1153)
- general: Add `IncludeConfig` support, `~/` path expansion, and CamelCase `[ai]` config keys (#1181)
- general: Enable Matrix E2EE across all release targets in goreleaser and drop the `matterircd-e2ee` split (#979, #1109)
- general: Make AI features optional via the `noai` build tag (#1121)

## Enhancement

- general: Unify cross-bridge config options and fix parity gaps across bridges (#1180)
- general: Expand Markdown-to-IRC formatting (headings, lists, rules, images, tables, escapes, inline code), convert ASCII grid tables in code blocks to Unicode boxes, and add `MarkdownLinkText` and `MarkdownLinkURL` options (#1129, #1137, #1138, #1140, #1145)
- general: Respect `MarkdownBlockQuoteChar` and `DisableMarkdownBlockQuote` in reply summaries (#1130)
- general: Add server-side `ThreadContextColor` support (#1149)
- general: Add `ReplyPrefix` option to override thread reply prefix (#1162)
- general: Add `SyncAwayStatus` option to control remote away sync (#1167)
- general: Add per-bridge `DisableAway` option to ignore `/AWAY` (#1193)
- general: Standardize default `SCROLLBACK` limit to 60 across bridges (#1161)
- general: Drop `sl`, `mt`, and `gc` prefixes from message and thread IDs (#1146)
- general: Mark bots with `Roles: "bot"` in Microsoft Teams, Google Chat, Mastodon, and Slack (`USLACKBOT`) and omit directory URL for bots (#1173, #1174)
- general: Standardize startup, user, and channel summary logs at INFO level (#1168)
- general: Set missing defaults in `setDefaults` and align `matterircd.toml.example` (#1172)
- general: Parallelize `go get` in Makefile to speed up builds and add profiling target (#1132, #1186)
- general: Support incoming `EnableFontColors` for Google Chat, Matrix, and Microsoft Teams (#1183, #1185)
- irc: Replace Mattermost-only anti-idle with cross-bridge `SetStatus` loop and add reactive anti-idle recovery (#1178, #1192)
- irc: Add `!$` shorthand for last received message/thread (#1164)
- irc: Defer joining `&users` until initial sync and async user prefetch complete, and defer joining `&messages` until after channel sync and replay (#1157, #1166)
- irc: Shed disposable typing and status events under queue pressure (#1165)
- irc: Preserve Markdown and emoji aliases when editing `/TOPIC` from IRC (#1194)
- irc: Push DM topics via `332 RPL_TOPIC` (#1144)
- irc: Report private channels in `RPL_NAMREPLY` and support multi-channel `MODE` (#1141)
- irc: Add sync, user, and LIST server notices (#1169)
- irc: Add duration timers to login, user-load, and initial Matrix sync notices, and include channel/DM, empty, and message counts in sync summary (#1182, #1188, #1191)
- irc: Merge Matrix E2EE enabled and session verification notices (#1189)
- irc: Set descriptive ircnames for local service users (#1176)
- irc: Omit file size in download notices when size is unknown (#1139)
- matrix: Render outgoing Markdown to Matrix HTML via `matrixclient` (#1128)
- matrix: Convert outbound IRC nick mentions to Matrix user IDs (#1152)
- matrix: Add `PostIDResolver` and restore Matrix event IDs (#1143)
- mattermost: Load unjoined public channels lazily on `/LIST` (#1159)
- slack: Load unjoined public channels lazily on `/LIST` (#1160)
- slack: Add async Slack user prefetch, `xoxc` edgeapi batching, and channel nicklist backfill (#1158)

## Bugfix

- general: Fix bridge race conditions, DM routing, regressions, and edge cases (#1179)
- general: Fix connect/reconnect history replay and remaining replay gaps across Rocket.Chat, Slack, Matrix, and Google Chat (#1147, #1148)
- general: Fix typos in example config and `ERR_ERRONEUSNICKNAME` text (#1151)
- irc: Disambiguate service nick collisions and fix `WHOIS` for services (#1175)
- irc: Use non-manual activity refresh and fix anti-idle lockout (#1187)
- irc: Preserve blank lines on replay and scrollback (#1183)
- irc: Sync `User.away` state in `CmdAway` and `loginTo` (#1131)
- googlechat, msteams: Resolve DM user IDs/nicks in `GetChannelID` (#1190)
- matrix: Keep joined 1-member Matrix DMs (#1169)
- slack: Refresh channel freshness on every reconnect for history replay (#1135)

# v0.35.0

## New features

- general: Add support for additional AI providers for EXPERIMENTAL AI summarizing of posts/threads/channels
  - OpenAI & OpenAI-compatible providers (#952)
  - DeepSeek (#1010)
  - Claude (#1011)
  - xAI & Meta Muse (#1012)
  - Google AI Studio API keys for Gemini (#1023)
  - OpenRouter (#1089)
- matrix: Add EXPERIMENTAL support for [matrix] bridge (#912, #951)
  - Support edits, deletions, typing, topics, membership, files, history, search, reactions, status, and spaces (#951)
  - Support end-to-end encryption (E2EE) via goolm build tag, device ID/session key display, verification status on login, interactive SAS device verification, and in-chat verification of other users (#951, #960, #966, #967, #969, #978)
  - Support room invitations and accepting them with /join (#965)
  - Support shared Mattermost config options, service commands, DefaultProvider, and configurable nick format (matrix.ReplaceColonChar) (#955, #958, #990)
  - Support WHOIS details, user status, and DirectoryURL (restricted to DefaultProvider homeserver) (#977, #1046, #1064)
  - Support emoji/unicode suffixes, deleted message text, pinned/unpinned events, and reaction removals with thread context (#991, #1020, #1043)
- slack: Overhaul Slack bridge using matterbridge/slackclient to achieve feature and config parity with Mattermost and Matrix (#1030, #1049, #1057, #1058, #1060)
  - Add xoxc/xoxd cookie login support and RTM WebSocket authentication (#1030)
  - Add thread IDs, message actions, DETAILS URLs, reactions, typing, file events/attachments, nick, ping, and member counts (#1039, #1048, #1056)
  - Add service commands (SUMMARIZE, SEARCH, SCROLLBACK, DETAILS, etc.) and scrollback/replay history support (#1045)
  - Add real-time lifecycle sync events, disconnect/reconnect notices, WHOIS details, custom status & expiration, and workspace-scoped DirectoryURL support (#1046, #1047, #1051, #1055, #1065)
  - Add Block Kit rendering, unfurl previews, quoted code blocks, archive link IDs, and Mattermost-style pinned/unpinned & attachment formatting (#1043, #1044, #1049, #1058, #1060)
  - Support Slack RealName and Enterprise Grid nick resolution (#1037)

## Enhancement

- general: Refactor AI summarization into a dedicated ai package with updated default models, retry/backoff on timeouts and transient errors, and streaming JSON decoding (#1024, #1026, #1027, #1032)
- general: Include AI provider, model, thinking mode, and detailed token usage (input cache hit/miss and output tokens) in summary notices & footer, and log summarization requests and metrics at INFO level (#1022, #1025, #1085, #1088)
- general: Support model overrides in SUMMARIZE and resolve shorthand Gemini model names (#1086)
- general: Support per-protocol lastviewed databases and namespace global event timestamps (#1003)
- general: Route IRC PASS to the bridge matching its Restrict list (#983)
- general: Consolidate SharedConfig fields across bridges and improve live config reload (#1061, #1062)
- general: Expand credential redaction in logs (#1050)
- general: Prioritize primary emoji aliases over tags and support inline closing code fences with bridge suffixes (#1041, #1042)
- general: Trigger Docker workflow on v* tag pushes to publish versioned images (#1091)
- irc: Make IRC max line length configurable (MaxLineLength) (#1082)
- irc: Support '!!' in @@ reaction syntax to react to the last sent message (#1017)
- irc: Use WHOIS identity in channel message prefixes and honor wire limits (#970)
- irc: Route login and sync progress to SERVER NOTICEs for PASS logins (#1019)
- irc: Route channel delivery failures as ERR_CANNOTSENDTOCHAN (404) (#1018)
- irc: Send replay headers as IRC NOTICE (#1090, #1093)
- irc: Only expose the service bot of the connected bridge (#1087)
- irc: Wait for login OK before starting channel sync and history replay (#1052)
- irc: Attach IRCv3 @time= server-time tags to delayed live events (#1063)
- matrix: Update matrixclient and filter unused Matrix events in /sync with a denylist (#975, #996, #998, #1000, #1002, #1014, #1016, #1070)
- matrix: Honour MatrixclientLogLevel, include room names in log messages, and log API calls and round-trip durations (#960, #976, #992, #1005)
- matrix: Reduce memory allocations and optimize member lookups, user resolution, and room queries (#1013, #1029)
- matrix: Process synced events on a worker goroutine and isolate initial sync (#997, #1005)
- matrix: Show own edits, deletions, and reactions with thread context, and track parent thread IDs in /lastsent (#1006, #1015)
- matrix: Support HideReactions and DisableShowOwnModified config options (#1049)
- matrix: Trigger channel sync after long disconnects (#1040)
- mattermost: Support Mattermost 12 and warn instead of failing on Mattermost versions below 7 (#1076, #1078)
- mattermost: Log Mattermost API round-trip durations (#1005)
- mattermost: Speed up Mattermost logout (#959)
- mattermost: Refresh offline/away status sooner and use GetStatusFresh for RPL_AWAY/WHOIS last-online info (#971, #972)
- slack: Cache channel metadata, joined state, and channel members (#1053)
- slack: Reduce lock contention, allocations, and logout blocking (#1072)
- slack: Align Slack API logging with Mattermost and Matrix and stop echoing tokens to IRC (#1030)

## Bugfix

- general: Self-heal channel and room names for Mattermost and Matrix (#962)
- general: Do not fall back to regular message on network errors when replying to a thread (#999)
- general: Check HTTP status code before decoding Copilot AI response (#1009)
- general: Make Mattermost and Matrix post retries idempotent to prevent duplicate messages on timeouts (#1031)
- general: Use wall-clock time for heavy sync threshold check (#1059)
- general: Snapshot BoltDB last-viewed cursors before replay sync, defer cursor updates for channels pending replay, and skip cursor updates when IRC socket writes fail (#1075, #1077, #1081)
- general: Restore 1000-event buffer on bridge eventChan (#1080)
- irc: Fall back to channel typing when thread root can't be resolved (#974)
- irc: Fix outbound DM sender nick and isolate Mattermost webhook override_username ghosts (#1028)
- matrix: Fix splitting / wrapping of lines & add HardLineSplit to prevent IRC message/line truncation (#953)
- matrix: Fix auto-join, incoming messages, DMs, echoes, identities, and logging (#954)
- matrix: Accept saved channel names carrying the default provider on join and keep channel name of restored rooms (#957, #1001)
- matrix: Show inferred DMs, handle channel <-> DM transitions, skip unjoined m.direct rooms, classify new DM rooms before persisting, and hide in-flight DM rooms (#968, #981, #982, #984)
- matrix: Force a full initial sync on start when E2EE is enabled (#973)
- matrix: Fix ghost nicks in typing/replay/search to use localpart/homeserver nicks (#989)
- matrix: Skip deleted notices for redacted edits (#993)
- matrix: Don't send typing indicators for threads (#995)
- matrix: Resolve thread root when replying within a thread and resolve room fallback in GetPostThread (#1007, #1008)
- matrix: Fix topic updates for local non-public rooms and DMs (#1021)
- matrix: Avoid duplicating /sync-delivered messages on reconnect (#1063, #1083)
- matrix: Fix empty parent reply context in E2EE rooms (#1071)
- matrix: Preserve event ordering for room updates, initial invites, and E2EE late keys (#1073)
- mattermost: Refresh Mattermost HTTP session on 401 Unauthorized (#1033)
- mattermost: Stabilize postListToEvents sort and guard nil posts (#1079)
- slack: Route Slackbot system messages to system and use IRC nick for Adder/Remover (#1035)
- slack: Handle Slack channel_topic and channel_purpose events, and fix channel renames and private topic/purpose metadata (#1036, #1054)
- slack: Validate Slack token format on PASS auto-login (#1038)
- slack: Fix startup ordering, replay boundary duplicate, live update @time, and echo suppression (#1074)

# v0.34.0

## New features

- mattermost: Update EXPERIMENTAL sending of IRCv3 +typing message tags to include message / thread parent (#898, #900, #901, #905)
- mattermost: Include message parent/thead for EXPERIMENTAL IRCv3 +typing message tags received (#902, #903, #904)
- mattermost: Add EXPERIMENTAL support for IRCv3 server-time capability for replay history (#939, #942)
- mattermost: Add EXPERIMENTAL support for IRCv3 server-time capability for scrollback (#944)

## Enhancement

- general: Improve on message sent buffering to reduce chances of lines out of thread (#916)
- general: Remember the last two sent messages per channel so s/!!/ works after a delete (#918)
- general: Add support for country code flag emojis (#925)
- general: Update emoji handling adding Airplane / Flight naming synonyms (#940)
- mattermost: Debounce EXPERIMENTAL sending of IRCv3 +typing message tags (#899)
- mattermost: Sanitize default mentions in parent/reply messages to prevent constant highlights (#922)
- mattermost: Show custom status if set for both offline & online users; show last activity for online (#926, #928)
- mattermost: Show bots in user WHOIS (#927, #929, #931)
- mattermost: Add users' email, position, and photo in WHOIS (#932, #933)
- mattermost: Add custom Directory URL to appear in users' WHOIS (#938)

## Bugfix

- general: Fix memory and goroutine leaks and data races, and reduce per-message overhead (#909)
- general: Update message attachment markers to make it more like HTML tags (#913)
- general: Fix race condition with channel renames and showing the SERVER NOTICE (#915)
- general: Don't lose a held paste-buffer message on QUIT, PART or disconnect (#917)
- general: Fix joining channel on replay if not already joined (e.g. LazyJoin) (#924)
- general: Fix crash on being added to channel (#947)
- irc: Fix splitting / wrapping of lines & add HardLineSplit to prevent IRC message/line truncation (#941)
- irc: Rate-limit RPL_AWAY messages during PRIVMSG to avoid spamming user (#946)
- mattermost: Fix incorrect post edits showing as unpinned (#897)
- mattermost: Fix GetChannelName lookup; remove redundant & unused code (#906)
- mattermost: Fix to not show unpinned when post was edited removing just the link preview (#914)
- mattermost: Skip joining of group DMs as well, unless JoinDM or in whitelist/include (#923)
- mattermost: Handle empty message thread/post ID posts - do not allow them through (#930)
- mattermost: Fix channel replay to prevent replaying already seen join/part events (#934)
- mattermost: Fix padding when using unicode chars for short message attachment fields & values (#936, #937)
- mattermost: Inline single-line full-width attachment fields (#943)
- mattermost: Fix synchronizing user custom status updates (#945)
- mattermost: Fix to honor thread context settings on replay & scrollback (#948)

# v0.33.0

## New features

- mattermost: Add EXPERIMENTAL sending of IRCv3 +typing message tags (#850, #851)
  - Make sending of +typing events default with the option switched to disable if needed (#865)
- mattermost: Add support for AI thinking modes for the summarising service (#866)
- mattermost: Add support for GitHub Copilot for EXPERIMENTAL AI summarizing of posts/threads/channels (#871)
  - Allow overriding AI provider for EXPERIMENTAL summarizing of posts/threads/channels (#872)

## Enhancement

- general: Add PING command to allow measuring HTTP REST API (in addition to WebSocket with CTCP) (#858)
- general: Make stored last seen events per protocol in preparation for adding Matrix support (and other protocols) (#863)
- general: Add automatically replaying of last few posts when added to channel (#887)
- irc: Add support for customising how to preserve new/empty lines (#870)
- irc: Add option to exclude specific set of channels from replaying of history on connect / initial join (#878)
- irc: Apply IRC-to-Markdown conversion for TOPICs users update (#888)
- mattermost: Update user status on user activity and add status TTL to reduce chances of stale user statuses (#852)
- mattermost: Include Websocket Event PostEdited, PostDeleted, ReactionAdded for user activity (#855)
- mattermost: Handle users leaving team (leave_team / WebsocketEventLeaveTeam) (#873)
- mattermost: Set PART reason when user has left or is removed from team in Mattermost (#879)
  - Fix PART with reason when user leaves team (#882)
- mattermost: Show user status last online on offline/away/DND/OoO (#880)
- mattermost: Show timezone of user in away status when user not online (#881)
- mattermost: Log user last online and last activity (#885)
- mattermost: Add unicode for edited or deleted posts (#889)
- mattermost: Add showing pinned or unpinned posts (#893)
- slack: Add option to disable trying initial login to Slack when a single PASS arg is provided (#849)

## Bugfix

- general: Only update last events timestamp for content-bearing events; fix to use events' timestamp rather than time.Now() (#864)
- irc: Fix handling of CTCP to allow to self (#857)
- irc: Fix CTCP /me / ACTION for multilines - only first would be an action (#877)
- mattermost: Fix summarize to use post/thread ID by default (#848)
- mattermost: Fix parsing of WebSocket response to handle user statuses (#853)
- mattermost: Ensure user statuses are more up-to-date / reduce chances of stale user statuses (#854)
- mattermost: Swap out initial syncing of user statuses from using the WebSocket GetStatuses to the HTTP API to ensure correctness (#856)
- mattermost: Fix Mattermost Group DMs support (#861, #862)
- mattermost: Fix duplicate NICKs when a user changes their username/nick (#875)
- mattermost: Set online users not seen for a certain period of time offline; Fix so local time is not tied to last online (#883)
- mattermost: Fix issue with stale and incorrect user last online (#884)
- mattermost: Fix double-processing for message attachments (#886)
- mattermost: Fix custom status until to use the correct timezone location (#890)
- mattermost: Fix to honor custom status expiry time (#891)
- mattermost: Fix to surface errors in same window when replying to deleted message threads/posts (#892)
- mattermost: Fix truncating of edited, deleted, pinned, unpinned for code blocks (#894)

# v0.32.0

## New features

- irc: Add option for lazy-join as well as configurable replay history strategy; Better handle DMs missed (#745, #755)
  - Fix replaying channel history after reconnect (#748)
  - Switch and make lazy-join disabled by default (#750)
  - Split out LazyJoin exemptions from JoinInclude to LazyJoinExclude (#820)
- irc: Add modern IRC color codes for syntax highlighting (#783)
- irc: Add support for custom emoji aliases / emojis (#793)
- irc: Add support for EmojiMart / Emojione (JoyPixels) naming conventions (#829)
- irc: Add CTCP PING, TIME, USERINFO, and VERSION support (#836)
- mattermost: Add User-Agent to Mattermost HTTP API calls (#779)
- mattermost: Add EXPERIMENTAL support for IRCv3 +typing message tags (#764, #768, #845)
- mattermost: Add EXPERIMENTAL support for using AI assistance (currently Gemini AI) to summarize posts/threads (#802, #803)
  - Speed up summarising and reduce MM API calls by skipping GetFileInfo for posts (#822)

## Enhancement

- general: Updated Go dependencies (#756, #757, #760)
- general: Reduce noisy logging downgrading some DEBUG to TRACE level (#791, #792, #817)
- general: Update DM channel name handling so it's via the bridge to make it cleaner to support other protocols (#813)
- general: Move Mattermost server version check to bridge making mm-go-irckit protocol-agnostic (#814)
- general: Include the JOIN list the IRC client sends on initial connect to whitelist & bypass LazyJoin (#824)
- irc: Unify replay, scrollback, search, and detail adding support for various parsing such as message attachments, Markdown, emoji, etc. (#744)
  - Fix scrollback post ordering (#749)
- irc: Improve on reconnect and replaying of history (for DMs as well) (#753, #755, #766, #771)
  - Fix replay for DMs - mismatch in saved vs. retrieval (#812)
- irc: Add support for Markdown strikethrough formatting (#763)
- irc: Refactor message text formatting & syntax highlighting (#765)
- irc: Refactor maybeShorten further simplifying text formatting (#769)
- irc: Add support for Markdown links / hyperlinks (#787)
- irc: Split out emoji related from utils/formatters; Refactor emoji handling (#795)
- irc: Improve emoji & skin tone generation (#797, #798, #799, #800)
  - Add support for emoji and Markdown in topics to match behaviour in MM web UI / app (#801)
- irc: Allow JoinInclude to override LazyJoin; Enforce MaxReplayDuration for all replay strategies (#818)
- irc: Send 301 RPL_AWAY for DMs when user is marked away / offline / DND (#830)
  - Fix showing user away for when replying within threads (#831)
- mattermost: Add context support making it more resilient to network hangs and ghost connections (#743)
- mattermost: Add option to update channel header/topic (with search-and-replace) (#761)
- mattermost: Add support for creating new channels (#762)
- mattermost: Add support for System-wide Notifications / announcement banners (#770)
- mattermost: Add support for channel renames & updates (#772)
- mattermost: Update to use post calls with retry/rate limit handling (#773)
- mattermost: Reduce direct Mattermost Client calls and use matterclient with retry & rate limit handling (#774)
- mattermost: Handle deduplication of message, attachment text, and attachment fallback (#777, #788)
- mattermost: Add support for showing file name and size for attachments (#784)
- mattermost: Include reply count and last replied/updated at for post embeds / preview (#786)
- mattermost: Improve formatting and appearance of Message Attachments short fields (#794)
- mattermost: Reduce MM API calls for DMs by using caches (#804)
- mattermost: Reduce MM API calls by caching posts seen via the WebSocket (#805, #806, #807)
- mattermost: Improve logging with channel and user names, not just IDs (#826)
- mattermost: Use the user and channel cache for logging user and channel names (#827)
- mattermost: Add option to omit Message Attachment field titles to allow more condensed message(s) (#832)
- mattermost: Update to support handling of post preview / embeds for message attachments (#833, #834)

## Bugfix

- general: Fix reconnect failures, ignore logout failures when trying to reconnect (#746)
- general: Redact sensitive connect PASS & bridge login credentials from logs (#785)
- general: Fix crash with trying u.Srv.Channel() before channel is registered in memory (#823)
- irc: Switch from ANSI/terminal colors to IRC for better compatibility - not everyone uses a terminal IRC client (#747)
- irc: Fix mayJoin fallthrough bugs (#776)
- irc: Fix MOTD and LUSERS (#809)
- irc: Strip trailing spaces from lines sent to IRC client (#815)
- irc: Strip trailing new lines sent to IRC client (#816)
- irc: Include our list of channels to check if a user is in when doing a WHOIS (#835)
- irc: Use GetChannelsForTeamForUser to retrieve set of channels WHOIS user is in (#840)
- mattermost: Fix messages from system user to not have thread context (#767)
- mattermost: Fix to prevent duplicate LOGIN for mattermost (#810)
- mattermost: Fix double JSON unmarshaling; Replace json.NewDecoder(strings.NewReader() with json.Unmarshal() (#811)
- mattermost: Fix to use ExpiresAt to clear custom user statuses (#821)
- mattermost: Fix race where modifying/deleting wrong last sent message (#828)
- mattermost: Fix to better handle group DMs and avoid the getChannelIDTeam failures (#843)
- mattermost: Fix handling of channel renames (#844)

# v0.31.0

## New features

- general: Go version upgrade, v1.21 -> 1.24 (#661)
- general: Rework the "config" hot-reloading (#692, #712, #726)
- general: Add option to enable profiling with Go pprof (#727)
- general: Allow toggling of DEBUG & TRACE level logging as well as profiling on the fly without requiring a full restart (#728)
- mattermost: Add support for emoji and Markdown in Mattermost message attachments (#663)
- mattermost: Add support for showing embeds & preview for posts (#708, #711)
- mattermost: Add support for custom user statuses (#732)

## Enhancement

- general: Reduce memory allocations
  - Preallocate slices (#647)
  - Refactor CmdWho(), CmdNames() & SendNamesResponse() (#704)
- general: Reduce memory usage
  - Avoid string copying where we can (#648)
  - Use strings.Builder where we can (#650)
  - Replace with zero-allocation string splitting (#654, #655)
  - Improve how we handle emojis and reactions (#694, #701)
  - Improve how we handle line word wrapping (#696)
  - Switch BatchJoin() to use lazy allocation as well as zero-allocation (#700)
  - Improve how we handle Markdown processing (#702)
- general: Cleaner IRC disconnect / cose (#662)
- general: Reduce initial start up time by reducing throttling (#716)
- general: Sort channels on initial start up batch join (#716)
- general: Sort WHO, NAMES, LIST IRC replies (#731)
- general: Reduce logging noise on DEBUG level logging (#730, #735)
- general: Improve logging (#733, #737)
- mattermost: Allow overriding Markdown block quote character (#636)
- mattermost: Apply HTTP connection tuning (#638)
- mattermost: Better handle channels with large no. of users by batching getting user statuses (#643)
- mattermost: Reduce Mattermost API calls
  - Refactor pagination (#644, #645)
  - Cache team/users & channels on reconnect (#656, #715)
  - Replace user status gathering to use WebSocket and caching (#665)
  - Cache users & users in channels/teams (#667)
  - Cache channels (#668)
  - Reduce channel sync API calls on join / leave (#687)
  - Reduce channel sync API calls on various WebSocket events (#688, #738)
  - Remove duplicate GetPost() API calls when dealing with *reaction* events (#689)
  - Save channels' LastPostAt and have GetPostsSince() use it (#721)
  - Save channels' LastPostAt and have GetLastViewedAt() use it (#722)
  - Reduce for parent reply messages, especially for reactions (#736)
- mattermost: Improve connection aliveness check using a combination of WebSocket and HTTP API calls (#657)
- mattermost: Use Goroutines for parallel processing of events off the message channel (#658, #659, #669)
- mattermost: Reduce memory allocations / usage
  - JSON payload processing (#660, #717)
  - Disable WebSocket compression (#693)
  - Store a minimal "summarized" user info records (#697)
  - Improve Mattermost API data retrieval (#734)

## Bugfix

- general: Surface errors to user when cannot send DM as well as handler errors (#641)
- general: Fix handling of Markdown block quotes (#653)
- general: Improve locking so it's not held waiting on external API calls (#681)
- general: Improve locking so it's not held waiting for write/Encode to the connected IRC client to complete (#682)
- general: Rework the "config" hot-reloading fixing concurrent config map read & write crashes (#692)
- general: Surface errors on failing to listen/bind on network port and DB errors on start up (#729)
- general: Fix Goroutine & memory leaks on disconnect / reconnect accumulating on frequence occurances (#739)
- mattermost: Fix segmentation fault on login when no primary team (#646)
- mattermost: Fix handling of CTCP ACTION (/me) messages (#649)
- mattermost: Fix crash on "system" user lookup (#651)
- mattermost: Fix catastrophic backtracking / ReDoS in Markdown formatting RegEx (#666)
- mattermost: Fix infinite HTTP API loop (#670)
- mattermost: Fix to ensure all system messages are from the "system" user (#678)
- mattermost: Fix to ensure all tickets / timers are cleaned up (#679)
- mattermost: Fix handling of archived & converted channels (#705, #706)
- mattermost: Surface errors for when failing to join channels (#720)

# v0.30.0

## New features

- general: Convert IRC formatting / emphasis to Markdown (#546)
- general: Show emojis by converting their string/aliases to unicode (#564, #629, #631)
- mattermost: Add support for Slack Message attachments (#575, #597, #598, #599, #601, #629)
- mattermost: Add support for Direct Message (DM) header updates, as topics (#581)
- mattermost: Add support for Mattermost's own message attachments (#610, #611, #612, #613, #617, #618, #621, #622, #625, #629)
- mattermost: Add "details" service to show details on a specified Mattermost post (#605)
- mattermost: Add support for ephemeral posts (#614, #616, #624)
- mattermost: Add option to show own reactions "added to" or "removed from" posts (#630)
- mattermost: Add basic Mattermost channel header get & set (#615)

## Enhancement

- mattermost: Improve message search (#553)
- mattermost: Allow overriding Default Server & Default Team (#558)
- mattermost: Updated to support and work with Mattermost 11 (#591)
- mattermost: Improve Matterpoll messages (#602)
- mattermost: Allow showing own posts when edited or deleted (#603)
- mattermost: Allow prefixing code block texts (#606, #607, #608)
- mattermost: Reduce Mattermost API GetData() calls (#609)
- mattermost: Add support for markdown block quotes in addition to the usual bold & italics (#623)

## Bugfix

- mattermost: join and part/leave on message replay (#567)
- mattermost: Fix addition of edited/deleted postfix/suffix so not on a new line (#600, #628)
- mattermost: Fix crash for scrollback when no channel found or no access as reported in #586 (#604)

# v0.29.0

## Enhancement

- mattermost: Add option to only show messages in joined channels, nothing in &messages (#563)
- mattermost: Add option to only show messages in joined channels for file events also (#566)
- mattermost: Add option to show scrollback messages in the single/catchall &messages (#552)
- mattermost: Add command to part/leave channels (#569)

## Bugfix

- mattermost: Fix mentions for every message (#562)
- mattermost: Fix channels created for file events via DM - #571 (#573)

# v0.28.0

## New features

- mattermost: Add support for searching scrollback for specific posts/threads (#533)
- mattermost: Allow ignoring Mattermost server version when checking if supported (#541)
- mattermost: Support for mattermost version 9 (#548)

## Enhancement

- mattermost: Include thread context for matterircd style hex numbers for replay and scrollback (#545)
- mattermost: Emphasize system and reaction messages (#549)
- mattermost: Use static initialisation for regular expressions to optimize (#551)
- mattermost: Convert Mattermost markdown formatting / emphasis to IRC (#547)
- mattermost: Update scrollback to support @@msgthreadID and the MM postlist URL (#555)

## Bugfix

- mattermost: Fix incorrect msg/thread counters (#542)

This release couldn't exist without the following contributors:
@hloeung

# v0.27.1

## Enhancement

- general: Allow multiple instances of matterircd (#523)
- mattermost: Support mattermost version 8, drop support for version 6 (#539)
- mattermost: Improve on logging and make consistent with matterclient (#510)
- mattermost: Add caching of last sent msgs and 'lastsent' service command to show them (#520)
- mattermost: Update reactions so they're part of threads (#530)

## Bugfix

- mattermost: Add extra logging and fix return of wrong error (#529)

This release couldn't exist without the following contributors:
@hloeung

# v0.27.0

## New features

- mastodon: Add mastodon support (#500)

## Enhancement

- general: Add support for syntax highlighted code blocks (#501)
- mastodon: Add support for posting on timeline (#503)
- mattermost: Remove backwards compatibility support of last saved at state (#444)
- mattermost: Add support for tilde fenced code blocks (#506)
- mattermost: Reduce extra call to Mattermost server for files link (#509)

## Bugfix

- irc: Fix splitting of lines for ACTIONs (#499)
- irc: Ignore when our user status is "offline" (#504)
- irc: Ignore special channels (&users and &messages) (#507)
- irc: Remove unnecessary topic setting on channel join (#512)
- irc: Remove extra new lines showing in debug logging (#511)
- irc: Only remove from channel for channels we're in on channel_deleted
- irc: Set correct IRC PRIVMSG nick for file events too (#406)
- irc: Ensure colon present for empty messages per IRC protocol/spec (#517)
- irc: Only flip between away and online when actually away or not (#518)
- irc: Add basic support for syntax highlighting in code blocks (#515)
- mattermost: Remove support for mattermost 5
- mattermost: Handle replies to posts part of threadst
- mattermost: Reduce calls to Mattermost server by caching replies (#513)

This release couldn't exist without the following contributors:
@hloeung

# v0.26.1

## Enhancement

- general: Update matterircd.toml.example (#489)
- mattermost: Reduce UpdateChannelsTeam() calls (#493)
- mattermost: Add support for the Matterpoll plugin (#495)

## Bugfix

- mattermost: Update matterclient vendor/fix fetching list of channels (#494)
- mattermost: Fallback to use API for getting channel data when not in the cache (#490)
- mattermost: Fix "key required" crash when channel ID can't be found (#496)

This release couldn't exist without the following contributors:
@hloeung, @PeGaSus-Coder

# v0.26.0

## New features

- general: Add support for IRCv3 Client Capability Negotiation (#478)
- mattermost: Support mattermost 7 (#481)
- mattermost: Add new thread context to show both Mattermost thread/parent/root and post IDs (#474).
  - see `ThreadContext` in matterircd.toml.example

## Enhancement

- general: Add systemd service unit example (#475)
- general: Fix small typo on docker parameter (#469)
- mattermost: Do not split message on newlines (#482)
  - see `ShowContextMulti` in matterircd.toml.example to enable context on every line if needed.
  - this also fixes #426 where messages could get out of order

## Bugfix

- general: Update dependencies
- mattermost: Fix multiline replies to threads (#473)
- mattermost: Fix replaying to match addUserToChannelWorker (#484)

This release couldn't exist without the following contributors:
@hloeung, @mk-fg, @zodman

# v0.25.1

## Enhancement

- general: build arm6/7 docker images
- general: update dependencies (#465)

## Bugfix

- general: Fix RPL_MYINFO and move debuglevel output to MOTD (#466)
- mattermost: Use regexp to fully parse thread replies (#460)
- mattermost: Fix possible panic in mattermost (#458,#467)

This release couldn't exist without the following contributors:
@jetpackdanger, @Zauberfisch

# v0.25.0

## New features

- general: Add automated docker builds
- general: Allow overriding handshake timeout. Fixes #438 (#439)
- mattermost: Support saving last viewed at state for multiple users (mattermost) (#425)
- mattermost: Add mattermost 6 support (#452)
- mattermost: Allow overriding client timeout (mattermost) (#449)
- mattermost: Allow overriding the anti-idle channel and interval (mattermost) (#441)

## Bugfix

- general: Fix word boundary and grammar of error messages (#443)
- mattermost: Fix to ensure reply message is on the same line as last message line (mattermost) (#447)
- mattermost: Addition and removal of user to/from team from system (mattermost) (#442)
- slack: Fix segfault when bot user fetch fails (#440)

This release couldn't exist without the following contributors:
@hloeung, @Aketzu

# v0.24.2

## Bugfix

- general: Return ERR_NOTREGISTERED when trying to join before registration (#434)
- mattermost: Fix incorrect nick for reaction removal (#433)
- mattermost: Preserve leading whitespace and for code blocks, new/empty lines. Fixes #420 (#432)
- slack,mattermost: Use unbuffered eventChan for slack/mattermost. Fixes #426 (#436)

This release couldn't exist without the following contributors:
@hloeung, @Peter4825

# v0.24.1

## Enhancement

- mattermost: Don't show warning if lastViewedAt state file doesn't exist, also create it early (#423)
- slack: update vendored library

## Bugfix

- mattermost: Fix ordering of events (such as code blocks) (#419)
- mattermost: Save last viewed at state on logout and only use stored last viewed at if newer than what the server knows (#422)
- slack: Make sure receiving item message isn't nil (slack). Fixes #428 (#429)

This release couldn't exist without the following contributors:
@hloeung

# v0.24.0

## New features

- mattermost: Add context for reactions (#408)
- mattermost: Add option to hide reactions; also hide our own (#415)
- mattermost: Fix channel mentions and add option to disable channel mentions as IRC NOTICEs (mattermost) (#418)
- mattermost: Show Mattermost message/thread IDs for file attachments (#396) (was already in v0.23.1)
- mattermost: Show scrollback in same channel/query window (mattermost) (#393) (was already in v0.23.1)

## Enhancements

- mattermost: Save lastViewedAt on topic change events (#417)
- slack: Save message IDs and use them for local echo prevention (#409)

## Bugfix

- general: Set correct IRC PRIVMSG nick when receiving direct messages (#407)
- general: Fix buffer flushing yet again (#411)
- mattermost: Handle SIGSEGV nil pointer for event.ParentUser (#412)

This release couldn't exist without the following contributors:
@hloeung, @the-real-ed, @Aketzu

# v0.23.1

## Bugfix

- slack: Use conversation API for DM (slack). (#402) Fixes #400
- slack: Fix regression, increase user pag to 1000 (slack) #403
- general: Fixed buffer flushing (#398)

This release couldn't exist without the following contributors:
@hloeung

# v0.23.0

Big shout-out to @hloeung for doing most of the work for this release!

## New features

- mattermost: Replay only messages not seen; also make it clear when replaying #373
- mattermost: new ForceAntiIdle option - Allow forcing anti-idle #369
- mattermost: Allow adding or removing reactions #386
- mattermost: Add scrollback support for direct messages (DMs). Fixes #385 #388

## Enhancements

- mattermost: Add prefix showing messages are replies to threads when using Mattermost ThreadContext
- mattermost: Save lastViewedAt and load on start up (#313) #368
- mattermost: Add logging when replaying logs #377
- general: Handle events after initialization use buffered channel #383

## Bugfix

- general: Flush buffer on ctcp action. Fixes #367 #371
- general: Sanitize nicks, replace invalid chars with dash #374
- general: Sanitize nick before sending PRIVMSG irc command #378
- general: Flush buffers on reactions, allows adding various reactions in sequence, also replies to threads or message modifications #387
- general: Fix fd leak - Timeout unused handshake after 10 seconds. Fixes #390 #392
- general: Space separate 'download file' #394
- mattermost: Fix panic with no postlist returned. Fixes #380 #384
- mattermost: Fix permissions issues when replying to threads in DM #389

This release couldn't exist without the following contributors:
@hloeung, @dfskoll

# v0.22.0

## New features

- mattermost: Allow modifying or deleting last message and by Mattermost message ID (mattermost) (#353)
- mattermost: Allow replying to your own last message to start new threads (mattermost) (#362)
- mattermost: Support 2fa authentication (mattermost) (#355)

## Enhancements

- general: Log useful timestamp (#364)
- mattermost: Save last viewed at state and use for replaying logs (#361)
- mattermost: Add optional Unicode ellipsis to save on screen real estate (#358)
- mattermost: Allow showing replies with Prefix/SuffixContext (#351)

## Bugfix

- mattermost: Do not show replies when hidereplies is enabled (mattermost) (#352)

This release couldn't exist without the following contributors:
@hloeung, @eyenx

# v0.21.0

## New features

- general: Reload certs using SIGHUP. Fixes #110
- general: Add a tlskey and tlscert configuration option
- mattermost: Support replying to old mattermost threads (#344)
- mattermost: Allow showing parent thread or message ID with PrefixContext / SuffixContext (#348)

## Bugfix

- general: Disable watchconfig on illumos. Fixes #345
- mattermost: Use override_username when available in backlog (mattermost) (#343)

This release couldn't exist without the following contributor:
@hloeung

# v0.20.2

## New features

- mattermost: Add ShortenReplies (#322). see matterircd.toml.example

## Bugfix

- general: Ignore private messages when not logged in (#331)
- general: Lock updateCounter against concurrent updates (#328)
- general: Ignore empty channels and non-channels for TOPIC (#339)
- mattermost: Move antiIdle to matterclient package. Fixes #327 (#329)
- mattermost: Update user after error checking (#330)
- mattermost: Fix nil User when using tokens (mattermost) (#334)
- mattermost: Use channel id from CreateDirectChannel (mattermost). Fixes #336 (#337)
- slack: Create a fake user when getting a botmessage (slack) (#333)
- slack: Fix missing botname, fix attachments without text (slack) (#335)

This release couldn't exist without the following contributors:
@Aketzu, @jetpackdanger

# v0.20.1

## New features

- slack: support SSO/SAML logins using xoxc-token and cookies. See <https://github.com/42wim/matterircd#slack-sso-login--xoxc-tokens>
- mattermost: Support for adding message/thread context at the end (#319). see matterircd.toml.example

## Bugfix

- general: Fix panic on nick change when not logged in
- general: Fix panic on sending to messages/users channels
- mattermost: Do not check alive while reconnecting. Fixes #318
- mattermost: Use always other user as channelID in DM for prefixcontext. Fixes #317
- slack: fix possible panic when self-message #321

This release couldn't exist without the following contributors:
@hloeung, @42wim

# v0.20.0

The refactor edition.
Be sure to look into the new [PREFIXCONTEXT.md](https://github.com/42wim/matterircd/blob/master/PREFIXCONTEXT.md) option for mattermost.

Thanks a lot to @cjwatson, @muesli, @hloeung, @vmiklos and @guilhermepiccoli for contributing and testing this release!

## Breaking changes

### Commandline switches

- Switched to viper for cmdline parsing, which does not support "short" flags. You'll need to use `--flag` instead of `-flag`. Eg `./matterircd --debug`
- Bridge specific configuration is now only in configuration file. This means the following flags have been removed: `-restrict`,`-mmteam`,`-mmserver`,`-mminsecure`,`-mmskiptlsverify`. You can set those in `matterircd.toml`, see the example file.

### Config changes

- `BlacklistUser` feature for slack has been renamed to `DenyUsers`.
- `JoinMpImOnTalk` feature has been renamed to `JoinDM` and is available for slack/mattermost
- `JoinInclude`, `JoinExclude` now support regexp (see matterircd.toml.example)

## New features

- general: New option `trace` to give even more output as `debug`. See matterircd.toml.example.
- general: New option `gops` to activate [gops](https://github.com/google/gops) for debugging.
- general: Allow binding to a Unix socket #276.
- mattermost: Add prefixcontext option which supports edits/deletes/reactions/threads (see matterircd.toml.example) and ([PREFIXCONTEXT.md](https://github.com/42wim/matterircd/blob/master/PREFIXCONTEXT.md))
- mattermost: Add option to use Nickname instead of Username #273 (See matterircd.toml.example).
- mattermost: Add option to disable showing replies/parent posts #283 (See matterircd.toml.example).
- mattermost: `JoinDM` option to enable groups/dm joining on startup.
- mattermost: Add thread replies to prefixcontext.
- mattermost: Add support for thread reply using prefixcontext.
- mattermost: Add support for deleting/modifying own messages.
- mattermost: Add support for "words that trigger mentions" (See matterircd.toml.example)
- mattermost/slack: `JoinOnly` option to only join these specific channels (see matterircd.toml.example).
- mattermost/slack: `JoinInclude`, `JoinExclude` now support regexp (see matterircd.toml.example).

## Enhancement

- general: Refactor using interfaces, will make it easier to update and add new bridges.
- general: massive speedups on joining large channels.
- general: less memory/CPU usage on large slacks/mattermost.
- general: Break longer messages at word boundaries #270.
- general: Move matterclient to pkg and refactor.
- general: Batch lastviewed updates.
- mattermost: Handle ratelimiting on frequent used paths.
- mattermost: Rewritten mattermost connection logic fixing goroutine leaks.
- mattermost: make `@ALL` messages also notices #288.
- mattermost: add support for updateuser event (realtime nick changes).
- mattermost: private channels are now shown with +p in irc
- mattermost: Convert /me commands from mattermost to irc /me. Closes #281
- mattermost: Handle deleted messages in mattermost.
- mattermost: Add reaction events (using prefixContext).
- slack: speed-up on large slack installations.

## Bugfix

- general: Refactor DMs and fix messages to self. Fixes #293
- general: Fix topic messages and check permissions. Closing #294
- general: Fix too many replay messages.
- mattermost: Changing topic also changes channel display name #284.
- mattermost: Images/links in private messages now are on the correct channel.
- mattermost: Ignore user join messages #280
- mattermost: Make mattermost away work. Fix #277
- mattermost: Fix goroutine leaks on multiple login/logout
- mattermost: Fix crash on quit without login #300
- slack: fix double messages on irc because of slack API changes, now using slack blocks.

# v0.19.4

## Bugfix

- slack: fix regression with slack library (#264)
- slack: fix an unexpected panic (#263)

# v0.19.3

## Enhancement

- general: Add UPDATELASTVIEWED command, and make DisableAutoView work consistently (#255)
- slack: Handle message edits and deletion (#260)
- slack: Add handling of reactions, stars and pins (#229)

## Bugfix

- mattermost: Fix a panic #247
- mattermost: Fixes incorrect users because of paging. #244
- mattermost: Fix outdated channel issue
- mattermost: Add paging so we can see > 200 users in a channel #248
- mattermost: Fix expired session panic #259
- general: Fix datarace #246
- general: Fix empty JoinInclude
- general: Fix panic #257

This release couldn't exist without the following contributors:
@Aketzu, @bucko909, @42wim

# v0.19.2

## Enhancement

- general: Add a default value matterirc.toml for the '-conf' flag (#240)
- slack: library updated
- mattermost: library updated
- mattermost: Add support for channel created/deleted events

## Bugfix

- mattermost: Remove ourselves from the channel when removed in mattermost. Fixes #233
- mattermost: Add/remove ourselves to the channel if we join using the GUI. #239
- mattermost: Update topics in mattermost. Closes #241
- mattermost: Fix pastes and attachments in direct message. Closes #228
- mattermost: Update channels if not known on join yet

# v0.19.1

## New features

- mattermost: Added support for disabling of automatic view flag updates (#226). See DisableAutoView in matterircd.toml.example
- slack: Add message showing enhancements and add slackbot to all channels (#230)

## Bugfix

- general: Fix tight loop (100% CPU). Closes #231

# v0.19.0

## New features

- irc: Add support for spoofing query messages. #195
  - You can now see your own messages you've typed on slack/mattermost web in irc
- irc: Add PasteBufferTimeout option (send ascii-art!)
  _ See matterircd.toml.example for an example.
  _ PasteBufferTimeout specifies the amount of time in milliseconds that messages get kept in matterircd internal buffer before being sent to
  mattermost or slack. Messages that will be received in this time will be concatenated together
  So this can be used to paste stuff like ascii-art or code.
  Default 0 (is disabled)
  Depending on how fast you type 2500 is a good number

## Bugfix

- slack: Correctly handle different nick and username #203
- slack: Ignore channel join messages #198

# v0.18.4

## Bugfix

- general: fix cli args not override configuration file #205
- mattermost: support multi DM-groups correctly #209
- mattermost: add correct support for personal tokens #208
  `Use /msg mattermost login <server> <team> <login> token=<yourtoken>`
- mattermost: Fix JoinInclude / JoinExclude logic when joining/parting channels. Also support #team/channel
- mattermost: Fix issue with empty channelname
- mattermost: Fix re-login on session expiry

# v0.18.3

## Bugfix

- slack: api changed, show uploaded files again

Because of changes in slack API and the forced use of pagination, big channels with lots of users can take a while to load.

# v0.18.2

## Bugfix

- slack: fix panic on websocket bug #189, #196

# v0.18.1

## New features

- mattermost: support mattermost 5.x

# v0.18.0

## New features

- general: Add debugmode true/false message in banner
- irc: Add PrefixMainTeam setting. Also set the main team name as prefix in the irc-channel. See matterircd.toml.example
- slack: Add support for login <team> <user> <pass> for slack (as addition to login <token>)

## Bugfix

- mattermost: update channels when adding/removing users to new channel. Alsso join channel when we are added. Closes 42wim/matterircd#178
- irc: fix NAMES reply to send entire member list
- irc: Use service for on-join topic changes (instead of your own username)
- irc: Handle \r, ACTION and colour sanitization everywhere
- irc: Fix concurrent map read/write. Closes 42wim/matterircd#188
- slack: Make sure to return for not implemented functions in slack. Closes 42wim/matterircd#186
- slack: Replace spaces to underscore in botnames. Closes 42wim/matterircd#184

# v0.17.3

## Bugfix

- slack: Fix issues with bots with spaces in the name
- mattermost: Actually join/remove users to channel when they join, not when they say something #113
- mattermost: Join/remove users when they're added by someone else. Use a system message to show this #175

# v0.17.2

## Bugfix

- mattermost: Fix message looping issue

# v0.17.1

## New features

- general: enable login via irc PASS command during handshake instead of PRIVMSG

## Bugfix

- mattermost: Update GetFileLinks to API_V4
- slack/mattermost: Fix issue with matterircd users not being able to chat to eachother
- slack: Do not join channels for single direct messages (slack)
- slack: Split fallback messages on newline (slack)

# v0.17.0

## New features

- general: mattermost configuration settings need to be migrated to `[mattermost]` settings. See matterircd.toml.example
- slack: Add BlackListUser config setting. Blacklist users from connecting to slack. See matterircd.toml.example
- slack: Add JoinMpImOnTalk config setting. Only join MultiPerson IM when someone talks. See mattericd.toml.example
- slack: Add Restrict config setting. Only allowed to connect to specified slack teams. See matterircd.toml.example
- slack: Add UseDisplayName config setting. If displayname is set, the message will be prepended with `<displayname>`. See matterircd.toml.example
- slack: also show messages from bots
- slack: reconnect on disconnects

## Bugfix

- &users join speedup on teams with massive amount of users (tested on 26k users)
- Only allow 1 login/logout in progress
- slack: Fix on-join race condition
- slack: Always add yourself to your channels (fixes problem with > 500 users channels)
- slack: remove carriage returns from topic
- slack: Autojoin new channel/group when invited
- slack: Join MpIm channel if we haven't joined it yet

# v0.16.8

## Bugfix

- Fix newlines in topic to client. Closes 42wim/matterircd#163
- Remove double part messages. Closes 42wim/matterircd#156
- mattermost: Fix away (mattermost). Closes 42wim/matterircd#165
- slack: Look into attachments if message is empty (slack). Fixes 42wim/matterircd#160

# v0.16.7

## Bugfix

- mattermost: Update lastview every 60 second as antiIdle (mattermost). Closes 42wim/matterircd#147
- slack: Make sure we only can execute comands if login is fully done. Closes 42wim/matterircd#154
- slack: Add invite support (slack). Closes 42wim/matterircd#159
- slack: Add list support (slack)
- slack: Fix channel parts for private channels
- slack: Add kick support (slack)
- slack: Allow to mention yourself.. Closes 42wim/matterircd#157

# v0.16.6

## Bugfix

- Strip IRC colors. Closes 42wim/matterircd#149
- slack: Replace mentions, channels, etc.. #13
- slack: Use displayname if possible (instead of name)
- slack: Enable LinkNames. (@here,@all) Closes 42wim/matterircd#152
- slack: Add topic change support (slack). Closes 42wim/matterircd#151
- mattermost: Print list of valid team names when team not found (42wim/matterbridge#390)

# v0.16.5

## New features

- Add support for private channels in slack #142

## Bugfix

- Slack: fixes join/parts #143, #146
- Slack: fixes away #144

# v0.16.4

## Bugfix

- Fix some messages going to &messages #140

# v0.16.3

## Bugfix

- Fix crash on /nick change when not logged in #141

# v0.16.2

## Bugfix

- Remove crash on channel lookup of private messages

# v0.16.1

## Bugfix

- Remove debug code which could cause a crash
- Only append channel name to sender once in &messages

# v0.16.0

## New features

- `-conf` option (for a config file). See https://github.com/42wim/matterircd/blob/master/matterircd.toml.example for an example. Thanks @slowbro for this PR.
- New config file options

  - JoinExclude: an array of channels that won't be joined on IRC.
    Messages that get sent to unjoined channels (but you're joined on mattermost) will
    get sent to the &messages channel.
    You can still /JOIN exclude channels.

  JoinExclude = ["#town-square","#boringchannel"]

  - JoinInclude: an array of channels that only will be joined on IRC.
    If it's empty, it means all channels get joined (except those defined in JoinExclude)
    Messages that get sent to unjoined channels (but you're joined on mattermost) will
    get sent to the &messages channel.

  JoinInclude = ["#devops"]

  - PartFake: a bool that defines if you do a /LEAVE or /PART on IRC it will also
    actually leave the channel on mattermost.
    Default false

  PartFake = true

- don't log passwords used with 'mattermost' and 'slack'. Closes #73

## Bugfix

- Already read messages are replayed again and again #130
- Update to latest mattermost (4.6) libs
- Deprecated flags `-bindinterface` and `-port` removed

# v0.15.0

## New features

- Support mattermost 4.2 and higher (4.x) (use mattermost v4 API)
- Add -mmskiptlsverify option to skip TLS certificate checks on mattermost

## Enhancements

- Display nickname, if set #120
- Replace IRC parsing function with shellwords like function to allow for passwords with spaces. (#8)

# v0.14.0

## New features

- Support mattermost 4.1
- Add initial support for slack

# v0.13.0

## New features

- Support mattermost 4.0

## Enhancement

- Show slack attachments if they have a fallback/contain text
- Show links even when public links are disabled #105
- Edited messages now have "(edited)" appended
- `-bind ""` now disables non-tls port-binding when you have `-tlsbind` specified #109

## Bugfix

- Long messages from mattermost will be split in multiple smaller messages #103
- Fix join/leave messages for recent mattermost versions #113, #104
- Ignore messages sent to &users #108
- Ignore posts that have a reaction (emoji) added #111

# v0.12.0

(thanks to @recht matterircd fork)

## New features

- Add KICK support
- Add INVITE support
- Also relay edited messages

## Enhancement

- Show the original message/author after replied messages
- Print timestamp of replayed messages
- Faster startup (joining channels)

## Bugfix

- Do not clear topic on empty /TOPIC command
- Fix various possible panics

# v0.11.6

## New features

- Support mattermost 3.10.0

# v0.11.5

## Bugfix

- Fix crash #97

# v0.11.4

## New features

- Support mattermost 3.9.0

## Enhancement

- Use props instead of ZWSP to check if message comes from matterircd (no more spaces after messages from matterircd -> mattermost)

# v0.11.3

## New features

- Support mattermost 3.7.0 and 3.8.0

## Bugfix

- Make public links (pasted images/attachments) work again

## New features

- Add support for public links in SCROLLBACK and SEARCH

# v0.11.2

## Bugfix

- Use correct status for /WHO #81
- Fix ISON for misbehaving clients #78

## New features

- Support mattermost 3.6.0

# v0.11.1

## Bugfix

- Fix crash on new channel joins #77
- Fix crash on channel join/leaves of other mattermost users #77

# v0.11.0

## New features

- Support mattermost 3.5.0
