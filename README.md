# aurral-discord-presence

Sets a Discord "Listening to" status from what an [Aurral](https://github.com/lklynet/aurral)
account is playing, in any client that reports plays to Aurral (web player, Aurral Pocket,
Feishin, Symfonium and other Subsonic apps).

The Discord side is a port of the Navidrome plugin
[discord-rich-presence](https://github.com/navidrome/discord-rich-presence-plugin) v2.0.0,
without the paused state: a pause clears the status.

It logs in to the Discord gateway with a user token. Discord's terms forbid automating a
user account, so the account can be banned for it. The Navidrome plugin had the same risk.

## How it decides what is playing

Every 5 s it calls `getNowPlaying` and `getPlayQueue` on Aurral's Subsonic API.

- **Now playing.** A client reports a track when it starts, and Aurral keeps that entry
  for one track length. Nothing removes it early, so a pause or a stop does not show up
  here.
- **Saved play queue.** Aurral's clients save the queue position on a steady rhythm while
  playing (5 s and 30 s have both been seen), and also off that rhythm (at a track
  change, while buffering, on pause). Once three saves have kept the rhythm for the
  current track, a queue that stops being saved counts as paused. The status then clears
  2.5 save intervals after the pause: about 18 s for a 5 s rhythm, about 80 s for 30 s.
  A single off-rhythm save says nothing, because a pause save looks the same as a
  buffering save.
- Subsonic clients that do not save the queue are only covered by the now-playing
  window. After a pause in one of those, the status stays up until the track would have
  ended.

The cover is Aurral's own. Discord cannot reach Aurral, so the service either serves the cover
itself on a public hostname (`COVER_BASE_URL`, port 8081, only `/c/<random id>.jpg`, held in
memory for 6 hours) or uploads it to uguu.se, as the plugin's uguu option did. The Cover Art
Archive is the last choice. Discord accepts an image URL without fetching it, so the service
loads Discord's proxy copy before it sends a status; a cover that does not load is replaced by
Aurral's icon instead of showing as "?". Without either it
shows Aurral's icon.

## Configuration

| Variable | Default | |
| --- | --- | --- |
| `AURRAL_URL` | `http://aurral.media.svc.cluster.local:3001` | |
| `AURRAL_USER` | | Aurral account whose plays are shown |
| `AURRAL_PASSWORD` | | Its local password (Subsonic password auth) |
| `DISCORD_TOKEN` | | Discord user token |
| `DISCORD_CLIENT_ID` | | Application ID of a Discord application you own |
| `ACTIVITY_NAME` | `Aurral` | |
| `DISCORD_STATUS` | `dnd` | The status sent with the activity, as the plugin did |
| `FALLBACK_IMAGE_URL` | Aurral's icon | |
| `COVER_BASE_URL` | | Public URL that reaches `COVER_ADDR`; set, the service serves covers itself |
| `COVER_ADDR` | `:8081` | |
| `COVER_UPLOAD` | `uguu` | Anything else turns the uguu.se upload off |
| `SHOW_BADGE` | `false` | `true` puts Aurral's icon on the cover as a small badge |
| `SHOW_ALBUM` | `false` | `true` sends the album as the cover's text. Experiment |
| `BUTTON_LABEL`, `BUTTON_URL` | | Both set: one button under the status. Experiment: Discord documents buttons for RPC apps only |
| `POLL_INTERVAL` | `5s` | |
| `HEALTH_ADDR` | `:8080` | `/healthz` answers 200 while polling runs |
| `LOG_LEVEL` | `info` | `debug` for more |

With the Aurral credentials empty it only serves `/healthz`. With the Discord values empty it
polls and logs what it would show. A rejected token (close code 4004) switches Discord off
until the pod restarts.

On SIGTERM it clears the activity before it exits.

## Build

```bash
go test ./...
docker build -t aurral-discord-presence .
```

A push to `main` publishes `ghcr.io/pxldi/aurral-discord-presence:sha-<commit>`.

## License

GPL-3.0, as the plugin it is ported from.
