# Ummka Push

Mobile notifications for [Ummka](https://github.com/muxx/ummka) alongside the official Mattermost apps.

- [Service](service/) sends Android notifications via FCM for one trusted installation.
- [Plugin](plugin/) currently observes the Mattermost hook on disposable servers. It does not yet register devices or forward notifications.

Run `make check` with Go and Docker Compose. Tests use isolated Mattermost servers and need no cloud credentials.
