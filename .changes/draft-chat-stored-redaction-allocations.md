### Reduce allocations when redacting failed request details

- Reuse the secret gate's JSON instead of encoding each detail twice. Only the masked gateway key skips the gate; nested and unmasked credentials still trigger scanning. Image compaction and optional PII masking run once after the scan.
- Verified with the unchanged allocation limit and focused credential, PII, image and logging tests. The masked-key fixture fell from 3,249 to 2,546 bytes per call on Windows/amd64.
