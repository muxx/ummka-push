# Ummka Push

Mobile notifications for [Ummka](https://github.com/muxx/ummka) alongside the official Mattermost apps.

- [Service](service/) sends Android notifications via FCM for one trusted installation.
- [Plugin](plugin/) registers Android devices per login and forwards message notifications in the background. Build it with `make bundle`.

Run `make check` with Go and Docker Compose. Tests use isolated Mattermost servers and need no cloud credentials.
