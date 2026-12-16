### Fixed — preserve separate backups when timestamps repeat
- Daily and pre-import snapshots now keep write order across clock rollback and restarts. Retention re-reads the directory after publication so gateways sharing a directory do not prune from stale listings.
- Snapshots are staged privately, synced, then hard-linked into place without overwriting an existing backup. Filesystems without hard-link support reject the snapshot and block the import. Interrupted older JSON exports no longer suppress the daily backup.
- Retention counts only complete JSON objects. After pruning, a missing or replaced safety snapshot blocks the import rather than reporting success.
- Verified the backup behavior introduced in `c28472fe` (#2565) with frozen clocks, a delayed writer, interrupted JSON, simulated unsupported hard links, 16 concurrent writers and 20 runs of the collision tests.
