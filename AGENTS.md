# Ummka Push

Read [README.md](README.md). Write concise English. Keep the README to purpose, status and quick start.

- Plan by layer in the workspace epics and RFCs. One branch and PR per epic, one commit per RFC. Check behavior against tagged Mattermost sources and both test servers.
- Keep the Go plugin in `plugin/`, the delivery service in `service/` and isolated tests in `integration/`. Prefer small changes and maintained libraries. Fix causes at the owning layer.
- Preserve Mattermost’s notification decisions and official delivery. Never wait for the service inside the hook. Bind devices to authenticated sessions.
- Keep deployment in a separate GitLab repository. Flux manages encrypted secrets. Never commit credentials or log tokens or message content.
- Pin tools and dependencies. Test success and failure paths. Run `make check` locally and in CI. Use disposable servers for tests.
- Keep release tags on their original commits. In GitHub Settings → Rules → Rulesets, check that an active tag ruleset blocks updates and deletions for `v*`. Retry the same revision or bump the version for changes.
- Freeze the revision during review. Merge after review and green CI, then update the default branch and clean up.
