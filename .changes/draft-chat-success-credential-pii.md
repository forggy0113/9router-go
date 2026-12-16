### Mask credentials even when successful request details contain PII
- Run credential masking before optional PII redaction. A PII match no longer short-circuits the credential scan.
- A synthetic request confirms that the stored success row contains both masks and neither original value.
