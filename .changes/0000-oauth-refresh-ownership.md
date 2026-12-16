### Keep OAuth refreshes tied to the account that owns the grant

- Fail queued `agy-acp` refreshes for every waiter when the Antigravity source disappears, is disabled or needs reauthorization. Only a changed ACP owner can hand a valid source back to another caller.
- Resolve the background refresh client from the locked account snapshot. Skip invalid or referenced ACP credentials and unavailable proxies. Guard both rotations and rejected grants against concurrent reconnects.
- Keep AutoClaw’s refresh token and pipe credential together, preserving the device and app suffix. Save each rotation before sending chat or retrying a 401 with the new grant.
- Clear OAuth cooldowns, failure counts and `reauth_required` on reconnect without dropping unrelated locks or status. Mocked refreshes and SQLite tests cover queued callers, reconnect races, proxy failure and both rotations. The PostgreSQL reconnect suite includes the same quarantine checks.
