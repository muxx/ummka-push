# Android delivery

Run `go run ./service` or `docker build .` from the repository root.

Supply these settings at runtime.

- `UMMKA_FIREBASE_PROJECT` — Firebase project ID for the Android app `muxx.ummka`.
- `UMMKA_PUSH_SECRET` — a random bearer secret of at least 32 characters for one trusted server.
- [Google Application Default Credentials](https://cloud.google.com/docs/authentication/application-default-credentials) with permission to send FCM messages.
- `UMMKA_LISTEN` defaults to `127.0.0.1:8080`. Use a private listener behind HTTPS. Keep request headers and bodies out of logs.

Send `POST /v1/android` with `Authorization: Bearer <secret>` and JSON containing `token` and a stable, opaque `event_id` (16–128 ASCII letters, digits, hyphens or underscores). A retry must reuse the ID. Send `registration_id` (64 lowercase hex characters) and `post_id` (26 UTF-8 bytes of Unicode letters or numbers) together. The service passes them to FCM for local routing. Neither grants access. Older plugins can omit both. Empty and null IDs are invalid. Upgrade the service first. Only add `preview` with `title` and `body` (up to 512 and 2048 UTF-8 bytes) when Mattermost permits those fields to leave the server. Omit it for ID-only notifications. The entire encoded JSON request must fit in 8,192 bytes. If escaping pushes it over the limit, drop the preview and send the same token, event ID and destination.

| HTTP | Caller action |
| --- | --- |
| 204 | FCM accepted the message. Device delivery is unconfirmed. |
| 400 / 401 | Fix the request or credentials. |
| 410 | Retire this registration if its token is still current. |
| 503 | Retry with backoff after `Retry-After` seconds. |
| 502 | Check the provider configuration and payload. Keep the token. |

The service holds no device registry. Do not share its credential across organizations.

## Runtime

Set `UMMKA_HEALTH_LISTEN` for the separate probe listener (default `127.0.0.1:9100`). For Kubernetes HTTP probes, bind to the Pod network with `:9100` and keep that port out of Services and public routes. `GET /healthz` returns 204 once both ports are bound. A successful response means the probe handler is running. A probe already in flight can finish during shutdown. It only checks the local process. It does not verify Google credentials or FCM connectivity.

The image runs as non-root and supports a read-only root filesystem. Set `securityContext.readOnlyRootFilesystem: true` on the Kubernetes container or pass `--read-only` to Docker. For rolling updates use `sleep 3` as the pre-stop command and allow at least 35 seconds in total. SIGTERM closes both listeners concurrently and allows 30 seconds to finish active requests.

## Releases

A `vX.Y.Z` tag publishes `ghcr.io/muxx/ummka-push:X.Y.Z` for Linux AMD64 and ARM64 and the matching [plugin archive](../plugin/). Anonymous pulls require a public package. Deploy by image digest.

Finish manual edits before `preflight` and wait for `release` to finish before editing again. Keep the default branch as the target of manual drafts. Once the tag exists, omit `target_commitish` on creation and use the default branch when publishing a draft to avoid [extra workflow permissions](https://docs.github.com/en/rest/releases/releases#update-a-release). GitHub selects Latest by date and version.

Retry the original tag and commit. To retry the image job, rerun from `preflight` or rerun the entire workflow so the same attempt checks drafts and published assets. If only `release` failed, retry that job. Use a new version for code changes.
