### Backup: keep scoped restores inside the selected providers

- Reject invalid scope selectors with HTTP 400 instead of treating them as full backups. A missing scope retains the legacy full restore from `decolua/9router` master `44e0aa4f`.
- Limit provider-only exports and restores to provider data, including older downloads carrying unrelated sections. Reject foreign rows and roll back connection ID collisions rather than overwriting another provider. This hardens the scoped extension from #2566, not an upstream scope feature.
- Require every selected collection before taking a snapshot or changing data. Missing, null, or mistyped collections do not authorize deletion. Explicitly empty collections still clear selected data, preserving live settings secrets.
- Verified through dashboard route tests with disposable SQLite databases, including malformed selectors, provider-only restores, empty exports, collision rollback, and legacy JSON and ZIP backups.
