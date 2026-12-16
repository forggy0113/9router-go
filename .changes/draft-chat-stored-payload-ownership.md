### Keep logging changes out of the caller's request
- Image compaction and stored PII masking now copy only the containers whose values change. Logging no longer rewrites a caller's nested maps or slices.
- Synthetic nested payloads verify that stored values change, originals survive, and unmodified content stays intact.
