# Mattermost plugin

Download `ummka-push-X.Y.Z.tar.gz` and its `.sha256` file from [GitHub Releases](https://github.com/muxx/ummka-push/releases). Run `sha256sum -c ummka-push-X.Y.Z.tar.gz.sha256` in the download directory and upload the verified archive in the Mattermost System Console.

To build from source, run `make bundle` at the repository root and use `build/plugin.tar.gz`. The bundle targets Linux AMD64 and ARM64. Tests run on Mattermost Team 10.10.3 and Enterprise 12.1.0.

1. Run the [delivery service](../service/) for one trusted installation.
2. Configure **Ummka Push URL** with its HTTPS base URL and **Delivery secret** with the same random value as `UMMKA_PUSH_SECRET`. HTTP is only accepted on numeric loopback. Keep the token and request bodies out of logs.
3. Enable the plugin. Keep mobile push enabled and leave the official Mattermost push server URL unchanged.

## Android registrations

Use the current Mattermost login at `/plugins/app.ummka.push/v1/device`. Plugin 0.2.0 requires conditional writes. Upgrade the client and plugin together.

First send `GET`. The 204 response includes a strong `ETag` for the user’s registry and no device data. Copy the quoted value into `If-Match` on exactly one change.

- `PUT` with JSON `{"platform":"android","token":"<FCM token>"}` registers or replaces this session's installation. Repeat on token rotation. The platform and token together identify an installation. Each installation belongs to one login per Mattermost server. Only `android` is enabled.
- `DELETE` without a body removes this session's registration. Call before logout.

Both return 204 on success and advance the revision, including repeated removal. Missing conditions return 428. A stale revision returns 412. Check that the operation still applies before reading a fresh revision. Never automatically replay a superseded request.

A confirmed DELETE invalidates older writes even when their client timed out. A timeout alone does not confirm removal.

PUT returns the opaque `Ummka-Push-Registration` header (64 lowercase hex characters). Map it to the current login locally. Repeating the same binding keeps the ID. Rotation or handoff changes it. Ignore notifications for unknown registrations. Errors include 400 for invalid input, 401 for a missing or invalid login and 503 for unavailable session or registration storage. The plugin keeps the 64 most recent distinct registrations per user in Mattermost's plugin KV store. A new login at capacity replaces the oldest registration, even if still active. The official device ID stays untouched.

On account switch, remove the old login before registering the new one. A successful registration on the same phone also supersedes any previous account on this server, even if its session is still valid. Each attempt, including retries, checks the active binding. A failed registration can leave delivery disabled until the client retries. Other servers manage their own bindings.

Use a primary database for Mattermost session and plugin KV reads. Asynchronous SQL read replicas can return stale sessions or tokens and are unsupported. Each registration change, including a repeated request, must pass a compare-and-swap on the writer.

Successful removal or rotation excludes the old token from subsequent delivery decisions. A request past its final registration check can still complete, including one already handed to the relay.

## Delivery limits

`NotificationWillBePushed` also receives alerts from other plugins. The Android relay handles standard chat messages with a post ID, no subtype and the default transport. It skips Calls (`sub_type=calls`), other nonempty subtypes, VoIP and non-message notifications. ID-only pushes omit previews. Check other notification plugins before deploying, since a later hook can still cancel or edit the official push.

Delivery is best effort. A restart, overload or failed session check can drop an event. Each attempt rechecks the registration and session. Transient service failures get up to two retries within five minutes with the same event ID. A 410 response retires only the rejected registration.
