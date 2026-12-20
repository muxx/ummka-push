# Ummka Push

Mobile notifications for [Ummka](https://github.com/muxx/ummka) alongside the official Mattermost apps.

- [Service](service/) sends Android notifications via FCM for one trusted installation.
- [Plugin](plugin/) registers Android devices per login and forwards message notifications in the background. [Download a release](https://github.com/muxx/ummka-push/releases) or build it with `make bundle`.

Run `make check` with Go, Docker Compose, jq and sha256sum. Tests use isolated Mattermost servers and need no cloud credentials.
