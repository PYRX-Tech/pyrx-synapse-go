# Changelog

## Unreleased

### Added
- `Client.Send` generates a random UUID v4 `idempotency_key` when `SendParams.IdempotencyKey` is empty and reuses it on every automatic retry, so a retried send cannot deliver a duplicate email. A caller-supplied key is sent unchanged. The caller's `SendParams` value is not modified. `Track`, `Identify` and the other methods are unchanged.
- README documents the generated key, retry reuse, the 24 hour server window and the `409 idempotency_in_progress` / `422 idempotency_key_reused` / `503 idempotency_store_unavailable` codes.
