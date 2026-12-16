### Test: protect existing files during Gemini 400 regression checks

- Check both historical dump paths without deleting existing files or dangling links. Remove only the test's own symlink after verifying its target.
- Require an upstream 400 in both no-dump cases. On Windows, skip only the symlink case when a private symlink probe fails or the fixed `/tmp` directory is missing.
- Verified both no-dump cases with a local fake upstream on Windows. The symlink probe reported missing privileges on this host.
