# msg — Project Guide

## Working Convention

CLAUDE.md contains stable project knowledge: architecture, decisions, conventions, schemas, and routes. Update it when a technical decision is made or changed, a non-obvious constraint is discovered, or a feature is added/changed/removed. No permission needed — treat it as a working document, not documentation.

---

A simple public chat-room web app built with Go and HTMX. Real-time via Server-Sent Events. Redis is the sole data store. One active room ("Project BEMRØ", id `bemro`); the data model supports multiple rooms from day one.

---

## Tech Stack

| Layer | Choice | Notes |
|---|---|---|
| Language | Go (latest stable) | Standard library preferred; add dependencies deliberately |
| Frontend | HTMX | No JS framework; vanilla JS only where HTMX cannot reach |
| Styling | Plain CSS | No Tailwind or CSS frameworks |
| Real-time | Server-Sent Events | One `/events` SSE endpoint per room |
| Storage | Redis | All state lives here; no SQL |
| Auth | OAuth 2.0 / OIDC | GitHub, Google, authentik (OIDC, optional); bots via bearer JWT (optional) |
| Sessions | Signed cookies | HMAC-SHA256 token; 90-day TTL refreshed on each request |
| Emoji picker | emoji-picker-element | jsDelivr CDN; cached in IndexedDB |
| Link previews | Microlink API | Async, server-side; Redis-cached |
| Media uploads | S3-compatible (MinIO) | Presigned PUT; optional (disabled when `S3_ENDPOINT` unset) |
| Syntax highlighting | Chroma | Server-side; CSS generated at startup, served at `/static/chroma.css` |

---

## Project Layout

```
main.go                        # Entry point: wire routes, seed room, serve
internal/
  auth/
    oauth.go                   # OAuth flow; github, google, authentik; HandleLogin, HandleCallback, HandleLogout
    oidc.go                    # OIDC discovery; BotVerifier (bearer JWT → bot user)
    password.go                # Password auth; PasswordHandler.HandleLogin; POST /auth/password/login
    session.go                 # HMAC cookie sign/verify; SignToken, VerifyToken, SetCookie, ClearCookie
  handler/
    rooms.go                   # GET / → redirect /rooms/bemro; GET /rooms/{id}
    messages.go                # POST /rooms/{id}/messages (204); GET /rooms/{id}/messages (history)
                               #   PATCH /rooms/{id}/messages/{msgID} (author-only edit, 204)
                               #   DELETE /rooms/{id}/messages/{msgID} (author-only, 204)
                               #   hydrateMessages() — user+unfurl+reactions per message
                               #   sendPushNotifications() — async Web Push after save
    notifications.go           # Push subscribe/unsubscribe, mute, VAPID key, room members
    profile.go                 # GET/PATCH/DELETE /user/profile; POST /user/identities/{provider}/disconnect
    reactions.go               # POST /rooms/{id}/messages/{msgID}/reactions — toggle, SSE broadcast
    webhooks.go                # POST /hooks/{token} (unauthenticated); create/delete under /rooms/{id}/webhooks
    upload.go                  # GET /rooms/{id}/upload-url — presigned S3 PUT (optional)
    transcode.go               # POST /rooms/{id}/transcode — ffmpeg → H.264 MP4 → S3 (optional; needs ffmpeg)
    sse.go                     # GET /rooms/{id}/events — Redis Pub/Sub → SSE fan-out
    unfurl.go                  # fetchMicrolink(); isValidHTTPURL()
  middleware/
    auth.go                    # RequireAuth middleware (session cookie, or bearer JWT for bots); UserFromContext()
  model/
    types.go                   # User, Room, Message, Attachment, Reaction, Unfurl, MessageView
  redis/
    client.go                  # All Redis operations (typed helpers only — no raw commands in handlers)
  storage/
    s3.go                      # S3Client: PresignPut, PublicURL, KeyFromURL, DeleteObjects, MediaKey
  webpush/
    sender.go                  # Sender: Send(), SendToMany(); Config (VAPID keys)
  tmpl/
    render.go                  # Renderer; funcMap (renderText, linkify, reactionData, …); ChromaCSS
  testutil/
    testutil.go                # NewTestServer, NewTestServerWithPush, AuthCookie, SeedRoom, NoRedirectClient
  browser/
    browser_test.go            # E2E browser tests (go-rod / headless Chromium)
web/
  templates/
    base.html                  # Layout: HTMX, SSE ext, emoji-picker-element; theme/emoji/copy JS
    room.html                  # Room page; SSE wiring; all vanilla JS (scroll, upload, reactions, autocomplete)
    message.html               # Message partial (used for SSE push and initial render)
    reactions.html             # Reactions bar partial (used standalone for SSE reaction events)
    history.html               # Infinite-scroll history partial (sentinel + messages)
    unfurl.html                # Link preview card partial
    profile.html               # Profile section partial (lazy-loaded in settings dialog via HTMX)
    login.html                 # Login page (GitHub button; optional password form via PasswordAuthEnabled)
    error.html                 # Error page
  static/
    style.css                  # All styles
    favicon.svg
    sw.js                      # Service Worker (served at /sw.js, root scope, no-cache)
    chime.mp3                  # In-tab notification chime sound
cmd/
  createuser/main.go           # CLI: provision a password-auth account (email, name, bcrypt hash)
compose.yml                    # Docker Compose: app + Redis + RedisInsight + MinIO
Dockerfile / Dockerfile.prod   # Dev and production builds
.air.toml                      # Air live-reload config (dev)
```

---

## Routes

```
GET  /login                                — login page
GET  /auth/{provider}                      — start OAuth (github, google, authentik)
GET  /auth/{provider}/callback             — OAuth callback
POST /auth/logout                          — clear session
POST /auth/password/login                  — email+password login (only when ENABLE_PASSWORD_LOGIN=true)

GET  /                                     — redirect → last opened room (users:{uuid}:last_room) if accessible, else newest accessible room
GET  /rooms/{id}                           — room page (last 50 msgs)
GET  /rooms/{id}/events                    — SSE stream (Redis Pub/Sub)
POST /rooms/{id}/messages                  — post message → 204 (SSE delivers to all); optional reply_to=<msgID> (must be same room, non-system) else 400
GET  /rooms/{id}/messages?before=<ms>&limit=50  — paginated history partial
PATCH   /rooms/{id}/messages/{msgID}       — edit own message → 204 + SSE edit event
DELETE  /rooms/{id}/messages/{msgID}       — delete own message → 204 + SSE delete event
POST /rooms/{id}/messages/{msgID}/reactions — toggle emoji reaction → 204 + SSE reaction event
GET  /rooms/{id}/members                   — room member list for @mention autocomplete
DELETE /rooms/{id}/leave                   — leave room; if last member, deletes room + all messages → redirect /
POST /rooms/{id}/webhooks                  — create incoming webhook (members only; form: name) → panel partial showing the URL once
DELETE /rooms/{id}/webhooks/{webhookID}    — delete incoming webhook (members only) → panel partial
POST /hooks/{token}                        — unauthenticated; text as form field or JSON {"text": "..."} → 204 (400 empty/too long, 404 unknown token)
POST /rooms/{id}/active                    — record user as actively viewing room (updates last_active + viewing key)
POST /rooms/{id}/inactive                  — clear viewing key immediately (called via sendBeacon on hide)
GET  /rooms/{id}/upload-url?hash=&content_type=&content_length=  — presign S3 PUT (optional)
POST /rooms/{id}/transcode                 — raw video body (video/*, ≤100 MiB) → ffmpeg → S3 → attachment JSON (optional, with S3)

GET  /push/vapid-public-key                — VAPID public key (unauthenticated)
POST /push/subscribe                       — save Web Push subscription
DELETE /push/subscribe                     — remove Web Push subscription
GET  /settings/mute                        — get current mute state
POST /settings/mute                        — set mute duration (1h/8h/24h/168h/forever)
DELETE /settings/mute                      — clear mute

GET  /user/events                          — user-level SSE stream (unread badges, future cross-room events)
GET  /user/profile                         — profile section partial (HTMX, lazy-loaded in settings dialog)
PATCH /user/profile                        — update display name (unique; re-renders profile partial)
PATCH /user/avatar                         — update avatar (provider URL or S3 upload)
GET  /user/avatar/upload-url               — presign S3 PUT for custom avatar (image only, 5 MiB max)
POST /user/profile/delete                  — delete account (requires confirmation="DELETE"); HX-Redirect → /login
POST /user/identities/{provider}/disconnect — unlink OAuth provider (refused if last auth method)

GET  /sw.js                                — Service Worker (root scope; no-cache)
GET  /static/*                             — embedded static files (immutable cache)
GET  /static/chroma.css                    — generated syntax-highlight CSS

Note: there is no `/avatar/` proxy route. Templates render `avatar_url` directly.
```

---

## Redis Key Schema

```
sessions:{token}                        Hash    id, name, avatar_url; TTL 90 days
oauth:state:{state}                     String  CSRF state; TTL 10 min (consumed on use)
users:{uuid}                            Hash    id, name, avatar_url, email, created_at (no TTL)
users:{uuid}:identities                 Set     "{provider}:{providerUserID}" members (no TTL)
users:{uuid}:push_subscriptions         Hash    endpoint → subscriptionJSON (no TTL)
users:{uuid}:mute_until                 String  unix ms timestamp or "forever"; TTL = mute duration (or none)
users:{uuid}:sessions                   Set     session tokens for this user (no TTL; for cascade delete)
users:{uuid}:last_room                  String  room ID most recently opened (no TTL); GET / redirects here if still accessible
identities:{provider}:{providerUserID}  Hash    user_id, name, avatar_url (no TTL; provider profile data); provider is github, google, authentik, bot (providerUserID = JWT sub), or webhook (providerUserID = the webhook user's own uuid)
name_index:{lowercase_name}             String  canonical uuid (no TTL; for display name uniqueness)
rooms                                   ZSet    room IDs scored by creation time (unix seconds)
rooms:{id}                              Hash    id, name
rooms:{id}:messages                     ZSet    message IDs scored by created_at (unix ms); cleaned on write
rooms:{id}:members                      ZSet    user IDs scored by last-post time (unix ms); no TTL
rooms:{id}:webhooks                     Hash    webhook ID → "webhooks:{sha256-of-token}" key (no TTL)
webhooks:{sha256-of-token}              Hash    id, room_id, created_by, created_at (ms); no TTL; the raw token is never stored
rooms:{id}:events                       Pub/Sub SSE fan-out channel
users:{uuid}:events                     Pub/Sub user-level SSE channel (unread badges, future cross-room events)
messages:{msg-id}                       Hash    id, room_id, user_id, text, kind, attachments (JSON), reply_to (parent msg id or ""), created_at (ms); TTL 30 days
reactions:{msg-id}                      Hash    emoji → count; TTL 30 days
reactions:{msg-id}:users                Hash    "{emoji}\x00{userID}" → "1"; TTL 30 days
reactions:{msg-id}:order                ZSet    emoji members scored by unix-ms of first-use; TTL 30 days
unfurls:{sha256-of-url}                 String  JSON Unfurl or "null"; TTL 24h (success) / 15 min (failure)
users:{uuid}:rooms:{roomId}:last_active String  unix ms timestamp; TTL 30 days (reset on each write)
users:{uuid}:rooms:{roomId}:viewing    String  "1"; TTL 90 s; reset by heartbeat every 60 s; cleared immediately by leave beacon
users:{uuid}:password                   String  bcrypt hash (cost 12); no TTL; only set for password-auth accounts
email_index:{email}                     String  canonical uuid; no TTL; written by createuser CLI
```

### Identity model

`user_id` stored in messages, reactions, and sessions is always a **UUID v4** (the canonical user ID). OAuth provider identities (e.g. `github:12345678`) live only in the `identities:` and `users:{uuid}:identities` keys and are never used as a user identifier elsewhere.

- `users:{uuid}` has no `provider` field — provider is identity-level, not user-level.
- Each identity hash (`identities:{provider}:{id}`) stores the provider's `name` and `avatar_url`, refreshed on every login. The user's **profile** name and avatar are separate fields on `users:{uuid}` and are only changed explicitly through the profile settings UI.
- On first login, the provider name is copied to the profile with uniqueness enforcement via `name_index`. If the name is already taken, a numeric suffix is appended automatically.
- Display name uniqueness is enforced by `name_index:{lowercase_name}` — one user may have a given name at a time.
- Email is **sensitive**: must only be exposed by profile-page endpoints. Do not include it in session hashes, SSE payloads, or any response not scoped to the authenticated user's own profile.
- Linking a second provider is done explicitly by a logged-in user (via `redis.LinkIdentity`); there is no automatic email-based merge.
- Email also grants privilege (`JOIN_APPROVER`), so only a provider-verified email may be stored. An authentik login stores no email: its `email_verified` claim is whatever the scope mapping says, and users may be able to edit their own address.

### Authentik login

Enabled when `AUTHENTIK_CLIENT_ID` is set. Endpoints come from OIDC discovery at `AUTHENTIK_ISSUER` on every login (no cache). The flow is authorization code → token endpoint → userinfo, like Google. An authentik login skips `ALLOW_LIST`: access is gated by the application's group binding in authentik.

### Bots

Enabled when `BOT_TOKEN_ISSUER` is set (startup fails if audience or group is missing). `RequireAuth` treats `Authorization: Bearer <JWT>` as a bot login and answers an invalid token with `401` + `WWW-Authenticate: Bearer`, never a redirect. Without the header, cookie auth runs as before.

`auth.BotVerifier` checks: RS256 signature against the issuer's JWKS, `iss`, `aud`, `exp` (required, 30 s leeway), and that the `groups` claim contains `BOT_TOKEN_GROUP`. The group check is msg's own and must stay: any authentik user can create an app password, and authentik may not apply the application's access policy to `client_credentials`, so the group claim is what stops a person from getting a bot token accepted.

JWKS is cached in memory: refetched on an unknown `kid` or after 1 h, at most once a minute. If a refetch fails, the cached keys stay in use for up to 24 h, then every token is rejected until a fetch succeeds. The fetch runs under the verifier's lock, so other bearer requests wait for it (up to 20 s if the issuer hangs).

`BOT_TOKEN_ISSUER` must be a provider used only for bots, separate from `AUTHENTIK_ISSUER`, so that a person's token is never a candidate.

A bot is an ordinary user with a `bot:{sub}` identity, no email and no session, created on the first valid token and named after `sub` (cut to 50 characters). A bot user is a bot if and only if it has that identity; nothing but `BotVerifier` can link one. Bots reach every `RequireAuth` route. A bot joins a room through an invite link (`GET /join/{token}`).

---

## SSE Payload Protocol

All payloads published to `rooms:{id}:events` use a prefix to identify type:

```
"msg:<html>"             → event: message   (HTMX sse-swap into #sse-message-target)
"unfurl:<msgId>:<html>"  → event: unfurl    (JS: innerHTML on #preview-<msgId>)
"reaction:<json>"        → event: reaction  (JS: JSON { msgId, reactorId, reactedEmojis, html })
"delete:<msgId>"         → event: delete    (JS: remove #msg-<msgId>)
"edit:<msgId>:<html>"    → event: edit      (JS: replace #msg-<msgId> innerHTML)
"memberstatus:<json>"    → event: memberstatus  (HTMX: re-fetch panel; JS: update own bell)
```

Payloads published to `users:{uuid}:events` (user-level channel):

```
"unread:<json>"          → event: unread   (JS: increment badge for { roomId }; sync topbar indicator)
```

On connect the server also sends:
```
event: version\ndata: <buildSHA>
```
Used by the client to detect deploys and trigger a reload.

---

## Three SSE Connections Per Client

The room page opens **three** `EventSource` connections:

1. **HTMX-managed** (`sse-connect` on `<section>`) → `/rooms/{id}/events`: handles `event: message` only via `sse-swap`.
2. **Vanilla JS-managed** (`room/sse.js`) → `/rooms/{id}/events`: handles `unfurl`, `reaction`, `delete`, `edit`, `memberstatus`, and `version`.
3. **User-level** (`room/user-sse.js`, imported from `app.js`) → `/user/events`: handles `unread` badge increments for other rooms. Guarded by `window.roomID` so it only connects on room pages.

Rationale for #1/#2 split: HTMX's SSE extension silently drops event types it is not `sse-swap`-ing.
Rationale for #3: user-level events (unread counts, future invites/DMs) are not room-scoped. Imported from `app.js` (not `room.js`) because it's a user-level concern, but gated to room pages since non-room pages have no sidebar badges to update.

---

## Mobile Top-bar Unread Indicator

On mobile (`≤640px`) the room sidebar is hidden. `#topbar-unread` in the site header (between logo and bell/profile actions) shows the room with the highest unread count plus a `+N` suffix for additional unread rooms. Clicking it navigates directly to the unread room (href updated dynamically by `syncTopbarUnread()`).

`syncTopbarUnread()` in `user-sse.js` queries visible `.room-sidebar__badge` elements, finds the highest count, and updates the indicator text and href. Called after each `unread` SSE event, on sidebar link click (badge clear), and on initial page load.

---

## Message ID Format

```
{unixMillis}-{userUUID}
```
e.g. `1712345678901-550e8400-e29b-41d4-a716-446655440000`. The user portion is always a UUID v4 — never a provider-specific identifier.

---

## Message Kind

The `kind` field on a message hash distinguishes message types:

| Kind | Meaning |
|---|---|
| `""` (empty) | Regular user message (default, backward compatible) |
| `"system"` | System notification (join/leave/added) |

System messages:
- Are created by `saveAndBroadcastSystemMessage()` in `internal/handler/messages.go`
- Rendered as centered text with horizontal rules (`.message--system` in CSS)
- Cannot be edited or deleted (handlers return 403)
- Skip unfurl and reaction hydration
- Preserve the real `UserID` for attribution; `Text` carries the display string

---

## Incoming Webhooks

Slack-style, post-only, one room each. The URL `BASE_URL/hooks/{token}` is the credential: the token is 32 random bytes (hex), shown once in the create response, and only its SHA-256 is stored (`webhooks:{sha256}`), so a Redis dump holds no working URLs.

Each webhook has its own author user: an ordinary `users:{uuid}` record with identity `webhook:{uuid}`, no email, no session, and not in `rooms:{id}:access`. The webhook ID is that user's UUID. Its display name is the webhook name, claimed through `redis.ClaimUniqueName` like any new user (a taken name gets a numeric suffix). Rendering, grouping and attribution need no special case.

`HandleWebhook` posts through `MessagesHandler.saveAndBroadcast`, the same path as `HandlePost` (SSE, unread, unfurl, push), but does not touch `rooms:{id}:members`, `last_active` or `viewing`. Text only: no attachments, no `reply_to`. One webhook has many concurrent callers, so `HandleWebhook` reserves its message ID with `redis.ReserveMessageID` and bumps the millisecond on collision; `HandlePost` does not. `text` is read from the body only, never the query string. Limits: 64 KiB body, 4000 characters of text, 50-character name, 20 webhooks per room.

Any room member may create or delete a webhook. Deleting removes the `webhooks:` key and the author user (`DeleteUser`), so its old messages render as "Unknown". `DeleteWebhook` only accepts IDs present in that room's `rooms:{id}:webhooks`; that lookup is what keeps it from deleting real users. `DeleteRoom` deletes the room's webhooks. Managed in the room panel (`room-panel.html`); other members' open panels do not live-update.

---

## Quote-Reply

Replies are ordinary messages with `reply_to` set; the timeline stays flat (no threads). `hydrateReply()` in `internal/handler/messages.go` loads the parent + author into `Message.ReplyTo`; a missing parent renders "Message deleted". `message.html` shows a `.message__quote` anchor to `#msg-<parent>` (native scroll; `.message:target` highlights) with a thumbnail of the parent's first image/video attachment when present. Parent text snapshot is taken at render time, so an edited parent is fresh on page load but stale on the SSE-pushed copy until refresh. Client: `room/reply.js` sets `#reply-to-input` and shows the "Replying to" strip; cleared on successful send, cancel, or Escape. Mobile: "Reply" item in the action sheet.

---

## Media Upload Flow

1. Client generates a 12-char random hex hash.
2. `GET /rooms/{id}/upload-url?hash=<hash>&content_type=<type>&content_length=<bytes>` → `{ upload_url, public_url, key }`.
3. Client PUTs directly to S3 using `upload_url`.
4. Client includes `{ url: public_url, content_type, filename: hash }` as JSON in the `attachments` form field on message POST.
5. Server validates content type and URL on POST; deletes S3 objects when message is deleted.

Allowed content types: `image/jpeg`, `image/png`, `image/gif`, `image/webp`, `video/mp4`, `video/webm`. Max size: **50 MiB**. Other image types (HEIC etc.) are re-encoded to JPEG client-side via canvas in `room/upload.js` before upload; unsupported files show an error chip instead of being dropped silently.

### Video Transcode Flow

`video/quicktime` (iPhone `.mov`, usually HEVC) bypasses presign. Client POSTs the raw file to `/rooms/{id}/transcode` (session cookie auth, `Content-Type: video/*`, max **100 MiB**). Server buffers to a temp dir, runs `ffmpeg` (libx264 veryfast, crf 23, aac, 4 threads, capped at 1920px wide, `+faststart`), `PutObject`s the result to S3 as `video/mp4` under the normal media key, and returns attachment JSON. Synchronous: the request stays open for the whole transcode. Response is `200` `application/x-ndjson`: a bare `\n` heartbeat every 10 s while ffmpeg runs (keeps iOS Safari's 60 s idle timeout and proxies from dropping the request), then one JSON line — the attachment, or `{"error":"…"}` on failure. Client parses the last line; the upload chip spinner covers the wait. Two concurrent ffmpeg jobs; others queue in-process. `ffmpeg` must be on `PATH` (installed in both Dockerfiles); `handler.FFmpegPath` is overridable for tests.

S3 key format: `rooms/{roomID}/{unixMs}-{userID}/{hash}.{ext}`

### Custom Avatar Upload Flow

1. `GET /user/avatar/upload-url?content_type=<type>&content_length=<bytes>` → `{ upload_url, public_url }`.
2. Client PUTs directly to S3 using `upload_url`.
3. Client PATCHes `/user/avatar` with `avatar_url=<public_url>` (same endpoint as provider avatars).
4. Server appends `?v={random}` cache-buster before storing in Redis.

S3 key: `avatars/{userID}` — one object per user, overwritten on re-upload. Allowed types: `image/jpeg`, `image/png`, `image/gif`, `image/webp`. Max size: **5 MiB**.

### Avatar Display

Templates render `avatar_url` directly (no proxy). For custom S3 avatars, the stored URL includes a `?v={random}` suffix that changes on every avatar update, busting browser caches for all clients. Provider avatar URLs (GitHub, Google) are stored as-is.

---

## SSE Broadcast Neutrality

SSE HTML is sent to **every** connected client verbatim — it must never contain per-viewer state.

**Reactions** — broadcast as neutral HTML (no `ReactedByMe` baked in) plus the reacting user's emoji list. Each client applies its own active state from `__myReactions` in JS, then calls `htmx.process()` on the swapped element.

**Owner controls (edit/delete buttons)** — always rendered in `message.html` with `hidden` by default. SSE publishes always pass `CurrentUserID: ""`. After every DOM insertion the client calls `applyOwnerControls(articleEl)`, which compares `articleEl.dataset.authorId` against `window.__currentUserID` and removes `hidden` when they match.

---

## Key Conventions

### Go
- Handlers are thin; business logic lives in `internal/` packages.
- `POST /rooms/{id}/messages` always returns `204 No Content`. Never return rendered HTML from POST — the message is delivered exclusively via SSE to avoid duplicates.
- All Redis operations go through typed helpers in `internal/redis/client.go`. Never scatter raw Redis commands in handlers.
- `context.Context` is threaded through all Redis and HTTP calls for proper cancellation.
- `middleware.UserFromContext(ctx)` retrieves the authenticated user; always available in protected routes.
- `model.MessageView` wraps `*model.Message` + `CurrentUserID` for templates that conditionally render owner-only controls.
- `Renderer.RenderString()` renders partials (SSE fragments) without the base layout and without wrapping in `pageData`.
- `Renderer.Render()` wraps data in `pageData{BuildVersion, Data}` — templates access `.Data.*` and `.BuildVersion`.
- New templates must be registered in `tmpl.New()` in `internal/tmpl/render.go`.

### CDN Policy
jsDelivr only. No other CDN without deliberate decision.

### No build step
No webpack, vite, or any frontend bundler. No TypeScript compilation. No Tailwind. Static files are embedded via `//go:embed web`.

---

## Decisions & Constraints

- **Login providers: GitHub, Google, authentik.** The handler rejects any other provider. Don't add one without a deliberate decision.
- **Sidebar grouping.** Rooms with fewer than three members in `rooms:{id}:access` are shown under "Direct"; all others under "Groups". Heuristic only — no room kind field exists. Split happens in `HandleRoom` via `Room.Direct`, set by `GetAccessibleRooms`.
- **Last room.** `HandleRoom` writes `users:{uuid}:last_room` on every render; `HandleRoot` prefers it over the newest room. PWA `start_url` is `/`, so app relaunch lands in the last room.
- **No room-creation UI.** Rooms are seeded at startup only (`SeedRoom` in `main.go`). `bemro` is the only active room.
- **No ORM. No SQL.** Redis only, through `internal/redis/client.go`.
- **App shell height is `height: 100%` on `html` and `body`, never `vh`/`dvh`.** In the installed Android PWA, Chrome resolves viewport units at load as if a 56px URL bar existed and does not re-resolve them, which pushed the composer off-screen until a rotation.
- **iOS home-screen app gets its own height rules** (`@supports (-webkit-touch-callout: none)` + `display-mode: standalone` in `style.css`). iOS reports the page as shorter than the screen by the top safe-area inset (873px of 932px on an iPhone 14 Pro Max), leaving an unused strip under the composer, so `html` is `100lvh` there. While a `textarea`/`input` has focus it goes back to `100%`, because iOS only scrolls the page up by the keyboard height and a full-height page would end under the keyboard; the composer also drops its bottom safe-area padding then.
- **Viewport meta sets `interactive-widget=resizes-content`.** The on-screen keyboard then resizes the layout (header stays visible, composer sits on the keyboard) instead of only panning the visual viewport. Without it, Chrome Android in a browser tab leaves a blank strip the height of its bottom bar between composer and keyboard. `room/scroll.js` observes `#message-list` so the list re-snaps to the bottom when the keyboard shrinks it. Ignored by iOS Safari.
- **No client-side routing.** Every navigation is a full or partial (HTMX) page load.
- **Sessions TTL: 90 days** — cookie + Redis TTL kept in sync; refreshed on every authenticated request.
- **Message TTL: 30 days** — both the Hash and the sorted-set entry are cleaned up.
- **Syntax highlighting** uses Chroma (server-side). CSS generated at startup for `github` (light) and `github-dark` (dark) themes; served from `/static/chroma.css`; integrates with the `[data-theme]` attribute system.
- **Emoji shortcode autocomplete** uses `emoji-picker-element`'s `Database` class exposed as `window.__EmojiDatabase` from the module script in `base.html`. The room page polls for it with `setInterval`.

---

## Environment Variables

```
REDIS_URL              redis://localhost:6379
SESSION_SECRET         64-char hex string (32 bytes)
BASE_URL               public-facing URL, e.g. http://localhost:8080
PORT                   default 8080
OPEN_REGISTRATION      "true" = anyone may log in; "false" (default) = ALLOW_LIST only
ALLOW_LIST             comma-separated emails permitted to log in

GITHUB_CLIENT_ID
GITHUB_CLIENT_SECRET
GOOGLE_CLIENT_ID
GOOGLE_CLIENT_SECRET

AUTHENTIK_ISSUER       exact OIDC issuer URL incl. trailing slash, e.g. https://auth.example.com/application/o/msg/
AUTHENTIK_CLIENT_ID    omit to disable authentik login
AUTHENTIK_CLIENT_SECRET

BOT_TOKEN_ISSUER       exact OIDC issuer URL of the bot provider; omit to disable bearer auth
BOT_TOKEN_AUDIENCE     required with BOT_TOKEN_ISSUER; must appear in the token's aud
BOT_TOKEN_GROUP        required with BOT_TOKEN_ISSUER; must appear in the token's groups claim

MICROLINK_API_KEY      optional; only needed above Microlink free-tier limits

S3_ENDPOINT            omit to disable media uploads (e.g. https://s3.example.com)
S3_BUCKET
S3_REGION              MinIO accepts any string (e.g. us-east-1)
S3_ACCESS_KEY_ID
S3_SECRET_ACCESS_KEY

VAPID_PUBLIC_KEY       base64url P-256 public key; omit to disable Web Push
VAPID_PRIVATE_KEY      base64url P-256 private key
VAPID_SUBJECT          contact URI, e.g. mailto:admin@yourdomain.com

ENABLE_PASSWORD_LOGIN  "true" to enable email+password login; unset/false = completely hidden
```

---

## Icon Generation

PWA icons are generated from `favicon.svg` using `rsvg-convert`. Do **not** use `logo_square_256.png` as source — the SVG is the source of truth.

Parameters (chosen via visual review — do not change without re-reviewing):
- Background: `#5865f2` rounded square, `rx="22.5"` on 100×100 canvas
- Padding: 15% each side; vertical optical nudge: +4.5 units downward

```sh
python3 - <<'EOF'
import subprocess
pad, offset_y = 15, 4.5
scale = round((100 - 2 * pad) / 22.0, 6)
svg = f"""<svg viewBox="0 0 100 100" xmlns="http://www.w3.org/2000/svg">
  <rect width="100" height="100" rx="22.5" fill="#5865f2"/>
  <g transform="translate({pad},{pad + offset_y}) scale({scale})">
    <rect x="0" y="0" width="22" height="16" rx="4" fill="white"/>
    <circle cx="5.5"  cy="8" r="1.75" fill="#5865f2"/>
    <circle cx="11"   cy="8" r="1.75" fill="#5865f2"/>
    <circle cx="16.5" cy="8" r="1.75" fill="#5865f2"/>
    <path d="M4 15.5 L2 20 L9 15.5" fill="white" stroke-linejoin="round"/>
  </g>
</svg>"""
open('/tmp/logo_icon.svg', 'w').write(svg)
for px, name in [(180, 'apple-touch-icon.png'), (192, 'logo_192.png'), (512, 'logo_512.png')]:
    subprocess.run(['rsvg-convert', '-w', str(px), '-h', str(px), '/tmp/logo_icon.svg',
                    '-o', f'web/static/{name}'], check=True)
    print(f'Generated web/static/{name}')
EOF
```

---

## Build

Build version is injected at build time:
```sh
go build -ldflags "-X main.buildVersion=$(git rev-parse --short HEAD)" .
```

---

## Testing

```sh
make test                                              # lint + Go (short) + E2E browser
go test ./... -race -timeout 60s -count=1 -short      # unit/integration only
go test ./internal/browser/... -v -timeout 120s       # E2E browser (go-rod / headless Chromium)
npm run lint                                           # JS linting (oxlint)
```

**Shared test helpers** — `internal/testutil/testutil.go`:
- `NewTestServer(t)` — miniredis + redis client + full mux + `httptest.Server`; all notification routes always wired
- `NewTestServerWithPush(t, sender)` — same, but wires a push sender for dispatch tests
- `ts.AuthCookie(t, user)` — seeds a session directly into miniredis, returns signed cookie
- `ts.SeedRoom(t, room)` — seeds a room record
- `testutil.NoRedirectClient()` — `*http.Client` that stops at 302

**Key patterns:**
- POST/DELETE/PATCH/reaction toggle all return **204**; tests assert status + verify pub/sub payload by subscribing before issuing the request.
- SSE pub/sub relay: read initial events first, then `time.Sleep(50ms)` to let the subscription register, then publish.
- Password tests use `bcrypt.MinCost` for speed.
- Browser SW tests: set up `browser.EachEvent` **before** calling `proto.ServiceWorkerEnable{}.Call(page)` to avoid missing the `workerVersionUpdated` event.
