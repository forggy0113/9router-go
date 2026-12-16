### Apply opt-in PII redaction to failed request messages
- Decode the stored failure payload for PII inspection even when the credential gate is clear. The previous walk missed typed message slices.
- A synthetic failed request verifies that only redact mode masks the stored email. Warn and off retain the original message.
