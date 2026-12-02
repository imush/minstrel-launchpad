# Subsonic bridge: design plan

Status: 2026-12-01. Phase 0 spike done (findings below); decisions settled.
Phase 1 core is built on branch `subsonic-bridge` (see "Phase 1 status").

## Goal

Make Subsonic-API servers (Navidrome, Gonic, Airsonic, Ampache, ...)
playable in Minstrel, and in any other UPnP/DLNA control point or renderer,
without teaching the app Subsonic. The launchpad presents each configured
Subsonic server as an ordinary UPnP MediaServer.

The app stays pure UPnP. Three reasons:

- Renderers fetch from server URLs, which is UPnP AV.
- MinimServer-style browse trees are defined by the server.
- Nothing has to be installed to browse at home.

See the Ideas discussion for the user-facing version of these arguments.

## Shape

```
Subsonic server  <--Subsonic API (authenticated)--  launchpad bridge  --UPnP-->  Minstrel / renderers
 (Navidrome :4533)                                   (LAN port, e.g. :7445)
```

The bridge is **one more UPnP server on the LAN**, served by the launchpad
on its own port. Everything that already exists then applies unchanged:

| Existing piece | What it does for the bridge |
|---|---|
| discovery / Registry | the bridge is registered internally (one entry per account), not discovered |
| `/api/info` | the app sees it in the home's server list |
| relay `/u/<ip:port>/` + rewrite | remote browse, stream and art; pinned TLS; paired devices only |
| transcode | mobile-data AAC, unless the bridge hands it to Subsonic (phase 2) |
| console | gains a "Subsonic servers" section |

**No SSDP announcement by default.** Minstrel reaches its servers through
the launchpad even at home. So by default an account is not announced on the
LAN; it appears only in `/api/info`, filtered per device (see "Accounts and
access"). Its UPnP endpoints listen on loopback and are reached through the
relay, which is where the device is identified. Other DLNA apps and
renderers don't see it, so nothing on the LAN can browse with an owner's
Subsonic account.

**Optional LAN announcement, for read-only accounts only.** A read-only
account can be ticked "Announce on LAN". The launchpad then also serves that
account as an ordinary DLNA server on a LAN port, announced by SSDP
(NOTIFY alive/byebye, M-SEARCH answers), for other control points and
renderers. On that port anyone on the LAN can browse it and stream from it,
like MinimServer. The console says so next to the tick. Accounts that may
write can't be announced; the console greys the tick out.

Announce opens the account **on the LAN only**. The DLNA port is not
reachable from outside, because the launchpad has no inbound ports. Away
from home, only paired devices reach the account, through the relay, by the
account's default access or a device's tick, exactly as without Announce.

An announced account is browsable by anything at home, so Announce also
raises the account's default access to **at least LAN**. A paired phone then
sees in Minstrel what any DLNA app on the same Wi-Fi sees. The console shows
"none" as unavailable while Announce is ticked.

| Settings | At home | Away |
|---|---|---|
| Announce, default LAN | everyone on the LAN | only ticked devices |
| Announce, default remote | everyone on the LAN | every paired device |

The launchpad has no announcer today, so it is new code. It is small, and
it is the only part that can slip to just after the MVP.

Renderers still have to fetch streams. Stream and art URLs in DIDL point at
the bridge's LAN address, with a signed token in the path, so a renderer can
fetch the stream without being paired. The app reaches the same URLs
through the relay, which rewrites them.

- The token names the account and the device that browsed, and expires after
  7 days.
- Every use re-checks that the device is still paired and may still use the
  account.
- Tokens for announced accounts carry no device. They stay valid only while
  the account is announced.

## Deployment shapes

Many Navidrome users run it on a VPS or seedbox, not at home. Phase 1 should
not rule this out, but building shape B waits until a user asks for it.

**A. Launchpad at home, Subsonic anywhere** (the default case):

- The bridge's Subsonic URL can be local (`http://127.0.0.1:4533`) or remote
  (`https://music.example.com`). Nothing else changes.
- Home renderers fetch from the home launchpad, which pulls from the cloud.
- Remote Subsonic calls are slower, so the response cache and timeouts
  matter more. Use HTTPS for remote URLs; the console warns about plain
  HTTP to a non-LAN address, since the token auth can be replayed.

**B. Launchpad next to Subsonic in the cloud** (e.g. the same Docker
compose):

- **Console:** it is home-network-only by design. On a VPS, reach it through
  an SSH tunnel to localhost. Document that; don't open it to the internet.
- **Discovery and Announce:** off. They are meaningless there, and Docker
  networks often can't multicast.
- **Access:** devices are never on the launchpad's LAN, so only *remote*
  default access and device ticks apply. The console should hide or explain
  the LAN options.
- **Reachability:** a VPS can accept connections, so no satellite is needed.
  This needs a public listening mode on 7443 with the existing pinned TLS.
  Check how the app's route detection treats a launchpad that is never
  local.
- **Home renderers playing from the cloud:** the stream links point at the
  cloud launchpad, and DLNA renderers can't check a pinned certificate. The
  options are plain HTTP with the signed per-object token, or a real
  certificate (ACME). This is the main open question for shape B.
- **Transcoding hand-off** (phase 2) matters most here, because VPS upload
  bandwidth costs money.

**Phase 1 requirements that keep B open:**

- any Subsonic URL;
- LAN features (discovery, Announce, LAN default access) switch off cleanly
  when unused;
- no assumption that the bridge and the renderers share a network.

## Accounts and access

Settled 2026-12-01. The console:

- **Subsonic servers** section: add a server (name, base URL). A server holds
  **one or more accounts** (user + secret). Each account is presented as its
  own UPnP server ("Navidrome — alice"), so the same Subsonic server with two
  users counts as two.
- Each account has **default access**, chosen from these values (shaped like
  `VideoReach`):
  - none (the default; explicitly granted devices only);
  - LAN (every paired device while at home);
  - remote (every paired device, anywhere).
- Each account also has a **read-only** flag. A default account, open to everyone,
  would normally be read-only.
- A read-only account can also be **announced on the LAN** as a plain DLNA
  server (off by default; see above).
- **Paired devices** each get a checkbox list of accounts. A ticked account
  is visible to that device wherever it is, in addition to the defaults. A
  per-device **write** tick on an account allows the playlist actions
  (phase 3) on that account.

Enforcement is in the launchpad:

- `/api/info` lists only the accounts the device may use from its current
  route;
- the relay refuses `/u/` requests to other accounts' bridge origins;
- write SOAP actions need the write grant.

The Subsonic credentials never leave the launchpad.

## Phase 0 findings (2026-12-01)

**Setup.** The test jail is `subsonic` on the NAS, DHCP 192.168.1.124, with
`boot=off` and its own jail, not the launchpad's. Music is mounted read-only.

- **Navidrome 0.64.2** comes from pkg, on :4533. Outbound services are off
  (insights, Last.fm, ListenBrainz, Gravatar). The test admin's password is
  in the jail at `/root/navidrome-admin.txt`.
- **upmpdcli 1.10.1 + libupnpp 1.0.5** were built from source; FreeBSD has
  no package. It needs:
  - pkg: libnpupnp, libmicrohttpd, jsoncpp, libmpdclient, meson, ninja,
    python312, py312-requests, py312-python-dotenv, py312-mutagen,
    **py312-sqlite3** (the plugin crashes without it);
  - pip: subsonic-connector.
- Config: `-m 2` (media server only), `plgproxymethod = proxy`,
  `webserverdocumentroot = 1`. The daemon is started by hand, with no rc.d
  script.

**Results:**

- **Minstrel browses and plays it** (the user tested it on the phone). The tree:
  - Albums (12 views, including newest, recently added and random);
  - Artists;
  - Songs;
  - Genres.
- **Track DIDL from upmpdcli:**
  - title, album, track number, genre, artist, duration, size, bitrate and
    sample rate are filled in;
  - there is one `<res>` (the original) and no alternatives;
  - stream and art go through upmpdcli's proxy on :49149, with no
    credentials in the URLs;
  - quirks: `parentID` is the Subsonic track id, not the container, and
    protocolInfo has a trailing space.
- **Ranges on upmpdcli's proxy:** `bytes=N-` works (206). A closed range,
  `bytes=a-b`, drops the connection. Our bridge must handle both.
- **Navidrome API:**
  - OpenSubsonic extensions: transcodeOffset, formPost, songLyrics,
    indexBasedQueue, transcoding, playbackReport, topSongsByArtistId;
  - **no `apiKey`**, so token auth (salt + md5) is the baseline.
- **Composer metadata** is there: songs carry `contributors` with role
  `composer` and `displayComposer`. A Composers folder is feasible.
- **Transcoding:** aac, mp3 and opus all work out of the box with
  `maxBitRate`.
  - AAC comes as raw ADTS (`audio/aac`), and opus as `audio/ogg`.
  - `estimateContentLength=true` gives a Content-Length, which is exact for
    AAC.
  - `timeOffset=600` on AAC returns the stream from 10:00, so seeking a
    transcode works.

**Still open:**

- whether M3U-imported playlists can be edited (check in phase 3);
- an rc.d script for upmpdcli, if the interim route is to be documented for
  FreeBSD users (Linux users have packages).

### Original phase 0 brief

Run Navidrome + upmpdcli (media-server only) in a **new** NAS jail, never
the launchpad jail, with a small library. Test Minstrel against it at home
and remotely through the launchpad.

What it answers:

- Do Minstrel's browse, search, queue, seek, art, CarPlay and Android Auto
  cope with a Subsonic-shaped tree? Note anything to copy or avoid.
- Navidrome specifics to verify:
  - seeking in transcoded streams (`timeOffset` / the OpenSubsonic
    `transcodeOffset` extension);
  - `estimateContentLength`;
  - which transcodings are configured by default;
  - the OpenSubsonic extensions it reports;
  - whether playlists imported from M3U files can be edited through the API.
- Whether the upmpdcli setup snippet in the Ideas post is right
  (`subsonicserverpath`?).

Output: a short findings note. If upmpdcli works, document it as the
interim route.

## Phase 1 status (2026-12-01)

**Built** on branch `subsonic-bridge`:

- **`internal/subsonic`:** a client with token or legacy auth and the read
  calls. Credentials are redacted from errors and stripped on cross-host
  redirects.
- **`internal/bridge`:**
  - one UPnP MediaServer per account under `/d/<account>/`: description,
    SCPDs, Browse, Search, capabilities and ConnectionManager;
  - the tree: Artists, Albums (7 views), Composers, Genres and Playlists;
  - track DIDL carries composer, conductor and album-artist roles;
  - stream and art proxies under `/m/<token>/`, forwarding Range;
  - search maps to search3, and composer-only searches are filtered by
    credits.
- **Composers come from song credits.** The bridge reads every song once
  (search3 with an empty query, in pages of 500) and caches the result for
  30 minutes. On the spike library that is 228 composers in about 4 s,
  matching Navidrome's own count.
- **Relay:**
  - checks each device against the account (grant, default access, route);
  - adds the secret and device headers for the bridge, and strips copies a
    client sent;
  - `/api/info` lists only the accounts the device may use from where it is.
- **Settings and auth:** the settings file gains `Subsonic` servers and
  accounts (mode 0600, checked). `auth.Device` gains `Subsonic` grants.
- **Console:**
  - a Subsonic servers section: add a server or account, test the login,
    choose who can use each account, the read-only and announce ticks,
    change a password, remove;
  - a per-device account checklist;
  - passwords are never sent to the page.
- **`-bridge`** sets the listen address (default `:7445`; `off` disables it).
- **Tests:** bridge gate, access, tokens, browse, stream ranges, composer
  filtering and search. Relay tests cover the header-forging cases and the
  per-device server list.
- **Checked end to end** against the spike Navidrome: a launchpad on the
  Mac, a paired test device, browsing, play with ranges, art, a
  renderer-style direct fetch, and the console in Chrome.

**Not yet done:**

- the SSDP announcer: "announced" accounts are reachable on the LAN but not
  advertised;
- a console status line per account (last error, track count);
- a music-folder choice;
- a test with the real app on a phone.

**Later, Navidrome-only:** Navidrome's native (web UI) API lists composers
directly (`/api/artist?role=composer`) and filters albums by role and by
configurable tags, including user-added ones. That would allow faster
Composers and MinimServer-style tag browsing. It is undocumented and
Navidrome-specific, so it would only be an optional fast path, used when the
server reports type `navidrome`.

## Phase 1: read-only bridge (MVP)

### Subsonic client (`internal/subsonic`)

- Auth:
  - prefer the OpenSubsonic `apiKey` extension when the server reports it;
  - otherwise token auth (`t = md5(password + salt)`, `s = salt`);
  - `legacyauth` (plain password) only if the user ticks it.
- Calls:
  - `ping`, `getOpenSubsonicExtensions`, `getMusicFolders`
  - `getArtists`, `getArtist`, `getAlbum`, `getAlbumList2`
  - `getPlaylists`, `getPlaylist`, `getGenres`, `getSongsByGenre`
  - `search3`, `getCoverArt`, `stream`
- JSON (`f=json`), with timeouts and a small response cache (artists and
  genres change rarely). Show server errors (code 40/41 = bad credentials)
  in the console.

### UPnP device (`internal/bridge`)

- Device description, ContentDirectory:1, ConnectionManager:1 SCPDs.
- One UDN per Subsonic server, derived from the server URL and user, so it is
  stable across restarts.
- Friendly name: "<server name> (Subsonic)", editable.
- SOAP actions:
  - `Browse` (BrowseMetadata + BrowseDirectChildren, paging with
    StartingIndex/RequestedCount, TotalMatches);
  - `Search`;
  - `GetSearchCapabilities`, `GetSortCapabilities`, `GetSystemUpdateID`;
  - `GetProtocolInfo`.

### Object tree

```
0
├── Artists        artists → artist/<id> → album/<id> → tracks
├── Albums         albums/newest | recent | frequent | alpha | random → album/<id>
├── Genres         genres → genre/<name> → tracks (paged)
└── Playlists      playlists → playlist/<id> → tracks
```

- Track object ID: `track/<songId>`, with parentID set to the container it
  was listed under. The same song listed in several places is the same id.
- If the server has several music folders, add a folder level, or a console
  choice of which folders to expose.

### DIDL-Lite for tracks

| DIDL field | Subsonic source |
|---|---|
| `dc:title`, `upnp:album`, `upnp:originalTrackNumber`, `dc:date` | song fields |
| `upnp:genre` | genre |
| `upnp:artist` | artist |
| `upnp:artist role="Composer"` | OpenSubsonic `contributors` / `displayComposer` (matters for classical listeners) |
| `upnp:albumArtURI` | `/a/<coverArtId>` on the bridge |
| `res` attributes `duration`, `size`, `bitrate`, `sampleFrequency`, `bitsPerSample`, `nrAudioChannels` | song fields; OpenSubsonic `samplingRate`, `bitDepth`, `channelCount` |
| `res` protocolInfo | `http-get:*:<contentType>:*` |

Containers get `upnp:class` (`object.container.person.musicArtist`,
`object.container.album.musicAlbum`, `object.container.playlistContainer`,
`object.container.genre.musicGenre`), `childCount`, and art.

### Search

Map the UPnP criteria Minstrel sends (`upnp:class derivedfrom ...` combined
with `dc:title` / `upnp:artist` / `upnp:album contains "x"`) to `search3`.
Results are split by class. Unsupported criteria return the closest match
rather than an error.

### Media endpoints on the bridge port

- `/s/<songId>`: stream. Proxies `stream.view` with the credentials and
  forwards `Range`. Phase 1 sends originals only (`format=raw`).
- `/a/<coverId>?size=N`: art. Proxies `getCoverArt`, and maps the size to
  Minstrel's thumbnail sizes.
- Credentials never appear in any URL a client or renderer sees.

### Settings and console

- `settings.Settings` gains `Subsonic []SubsonicServer{Name, URL, Accounts
  []SubsonicAccount{ID, User, Secret, LegacyAuth, Folders, Default (none |
  lan | remote), ReadOnly, Announce}}`; `Announce` is valid only with
  `ReadOnly`, and it raises an effective `Default` of none to lan. Secrets live in the existing settings file for
  now; it must be mode 0600, which needs checking.
- `auth.Device` gains `Subsonic map[accountID]Grant{Write bool}`.
- Console:
  - a "Subsonic servers" section to add, edit and remove servers and
    accounts, with a test-connection button (ping + extensions) and a
    status line (last error, track count);
  - on each paired device, a checklist of accounts with a write tick.

### Security notes

- By default an account is neither announced nor reachable on the LAN
  directly, and browsing needs a paired device with access to it.
- The exception is an announced read-only account, which is open to the
  whole LAN. That is the owner's explicit choice, and it can't write.
- Streams handed to renderers carry per-device signed, expiring tokens.
- Remote access goes only through the existing relay (pairing, pinned TLS).

## Playlists and favorites (built 2026-12-02, branch `subsonic-playlists`)

Done ahead of transcoding, as the user's "phase 2", together with the
relay-wide write permission from phase 3:

- `auth.Device.Write` (console tick "can change playlists on media
  servers", default off; `/api/info` reports it as `device.write`). Without
  it the relay passes only GET/HEAD/OPTIONS/SUBSCRIBE/UNSUBSCRIBE and SOAP
  actions that only ask (Browse, Search, Get*, X_Get*), checking the action
  in both the SOAPACTION header and the body. Anything else gets UPnP
  error 606 and `X-Launchpad-Error: write-not-allowed`.
- Subsonic accounts keep their own per-account tick, checked by the bridge.

- A device may write to an account when its console grant has the
  **can change playlists and favorites** tick and the account isn't
  read-only. Others get the read-only SCPD and `restricted="1"`
  everywhere; write actions from them answer 401.
- CreateObject / CreateReference / DestroyObject / UpdateObject (dc:title)
  as in the table below. Only the account's own playlists are writable;
  others' and smart (`readonly`) playlists stay restricted.
- Entries are `entry/<playlist>/<id>` with `refID="track/<song>"`. Subsonic
  has only positions, so the bridge keeps ids that survive other entries
  being removed (re-matched by song after outside changes; reset on
  restart). That is what the app's append-then-remove reorder needs.
- **Favorites:** a top folder (Songs, Albums, Artists from getStarred2), and
  the starred songs listed first under Playlists as a writable playlist:
  adding stars a track, removing unstars it.
- Checked against Navidrome 0.64.2 (`BRIDGE_LIVE_SETTINGS` live test).

## Phase 2: transcoding pass-through

- Each lossless track gets extra `res` entries next to the original,
  e.g. `/s/<id>?f=mp3&br=320`, `/s/<id>?f=aac&br=256`, limited to formats the
  server has configured (from the Phase 0 findings, or probed). Lossy
  originals get no extra entries.
- Minstrel's `ResourceSelector` and renderers pick among them; the
  "Also as" chip already shows the alternatives.
- **The relay hands mobile-data transcoding to Subsonic.** For bridge
  origins, the relay passes the `X-Minstrel-Transcode` profile to the bridge
  instead of starting ffmpeg. The bridge asks Subsonic for
  `format=aac&maxBitRate=N&estimateContentLength=true`.
- Seeking a transcoded stream:
  - use `timeOffset` / `transcodeOffset` if the server supports it;
  - otherwise fall back to the launchpad's ffmpeg path (which caches) or to
    the original.

## Phase 3: writable playlists

Prerequisite, worth doing on its own: **a per-device write permission in the
launchpad.**

- `auth.Device` gains `Write` (default off), set from the console or an
  invitation.
- The relay allows only read-only SOAP actions to every origin unless the
  device has `Write`:
  - Browse, Search, Get*Capabilities, GetSystemUpdateID
  - GetProtocolInfo
  - renderer control isn't relayed today; check this.
- `/api/info` reports the bit, so the app can hide write actions.

Then the bridge advertises `CreateObject`, `CreateReference` and
`DestroyObject`. The Playlists container gets `restricted="0"` and
`upnp:createClass` = `object.container.playlistContainer`.

| UPnP action | Subsonic call |
|---|---|
| `CreateObject` (playlistContainer in Playlists) | `createPlaylist name=` |
| `CreateReference` (track into playlist) | `updatePlaylist songIdToAdd=` |
| `DestroyObject` (playlist) | `deletePlaylist` |
| `DestroyObject` (entry `playlist/<id>/<index>`) | `updatePlaylist songIndexToRemove=` |
| reorder (later, if ever) | `createPlaylist playlistId= songId=...`, a full replace in one request |

- Writes run as the configured Subsonic user, so playlists belong to that
  account. All paired devices with Write share it. Mapping devices to
  separate Subsonic users is possible later.
- App side: #12 (add to server playlist) works unchanged once merged, using
  the standard actions.

## Phase 4: docs and rollout

- README section and the Unraid template overview.
- Update the Ideas discussion post. Ship to a few Navidrome users first.
- App: a clear error when "Add server by address" gets an HTML page.
  Independent of the bridge; can ship any time.

## Decisions (settled 2026-12-01)

1. **Several servers, several accounts each.** Each account is its own
   UPnP server.
2. **Access goes through the launchpad,** checked per device:
   - a default (none / LAN / remote) per account;
   - a per-device account checklist;
   - a write grant.

   A read-only account may optionally be announced on the LAN as a plain
   DLNA server. See "Accounts and access".
3. **Folders:** Artists / Albums / Genres / Playlists, plus Composers (the
   spike confirmed composer contributors).
4. **Secrets:** in the existing settings file to start.

## Rough effort

| Phase | Effort |
|---|---|
| 0 spike | an afternoon to a day |
| 1 read-only MVP | 1 to 2 weeks, of which UPnP plumbing ~2 days, Subsonic client ~2, tree/DIDL/search ~3, accounts + per-device access + console ~3; optional SSDP announcer +1–2 |
| 2 transcoding | 2 to 4 days |
| 3 write permission + playlists | ~1 week |
