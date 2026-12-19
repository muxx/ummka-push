# Ummka Push

Mobile notifications for [Ummka](https://github.com/muxx/ummka) alongside the official Mattermost apps.

The Mattermost plugin will forward eligible notifications to a Go service for Android (FCM) and iOS (APNs). The server keeps its existing push proxy.

**Prototype.** Run `make check` with Go and Docker Compose to test the hook on isolated Mattermost servers. No phone or cloud credentials required. The probe does not deliver to devices.
