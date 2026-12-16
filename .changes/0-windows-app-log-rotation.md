### Fixed

- Windows can now rotate `LOG_FILE` while the append-only writer is open. Writes wait for the new file during rotation. If reopening fails, logging continues in the archive and the next check retries before pruning it.
- A second rotation with the same timestamp waits for the next check instead of overwriting the earlier archive. The Windows writer preserves long local and UNC paths.
- Verified on Windows with `go test ./internal/log`, covering timestamp collisions, concurrent close and reopen, long paths, blocked renames and recovery from a failed reopen.
