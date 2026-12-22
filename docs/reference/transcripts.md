# Transcripts

A transcript is the full text of every request and answer. **Recording is off by default.** Turn it on only where you may store prompts, code and answers. Authorization headers are redacted, and bodies are stored in full.

There are two formats. Files in a local folder feed the dashboard. A stream to Azure keeps every call and an index of them, and needs no local disk.

## Record to a local folder

```bash
subrouter serve --transcripts ~/.subrouter/transcripts
```

This writes JSONL files keyed by agent type and session id under `by-agent/<agent-type>/by-session/<agent-session-id>.jsonl`. They include Subrouter metadata, redacted headers, HTTP/SSE body chunks, HTTP/SSE body summaries, and WebSocket message payloads as base64 with byte counts and SHA-256 hashes. Each event includes `agent_type` and `agent_session_id`; Codex events also include `codex_session_id` for matching `~/.codex/sessions` JSONL files. This is intentionally storage-heavy and can contain sensitive request/response payloads. Authorization-style headers are redacted, but bodies are stored in full. The dashboard's transcript list and the GCS and append-blob syncers below apply to this format only.

The synthetic model-catalog session is never recorded. Every Codex client polls `/models` continuously, all of it lands under one session id, and each poll would write the whole catalog body. On one shared server that single file reached 30 GB in two days and filled the disk. The daemon still reads its responses for quota signals.

When transcript recording is enabled, `/_subrouter/dashboard` serves an internal HTML dashboard over the same Subrouter listener. It shows token usage over time, usage by user email, usage by selected account, session assignments, transcript summaries, and links to sanitized transcript event JSON under `/_subrouter/transcripts/<agent-type>/<session-id>`. Raw internal trajectory JSON with decoded body text is available under `/_subrouter/transcripts/<agent-type>/<session-id>/raw`.

### Copy the files to Google Cloud Storage

To mirror transcripts to GCS without blocking proxy requests, also pass a `gs://` destination:

```bash
subrouter serve \
  --transcripts ~/.subrouter/transcripts \
  --transcript-gcs-uri gs://bucket/prefix \
  --transcript-gcs-sync-timeout 30m \
  --transcript-local-retention 24h \
  --transcript-max-local-bytes 2GiB
```

The daemon uploads with the GCS JSON API on a background interval. Local transcript writes stay on the request path; GCS upload failures are logged and retried later. Local cleanup only runs after a successful GCS sync. Files selected for cleanup are copied to an immutable `_archive/` object before local deletion so future resumed sessions cannot overwrite the only cloud copy.

### Copy the files to Azure

Azure blob storage is the other destination, and the only one that works off GCP: the GCS syncer authenticates through the GCE metadata server, so a Mac or a laptop can reach a bucket only by shelling out to `gsutil`.

```bash
export SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE=/var/lib/subrouter/transcript-azure-key   # or SUBROUTER_TRANSCRIPT_AZURE_SAS
subrouter serve \
  --transcripts /var/lib/subrouter/transcripts \
  --transcript-azure-url https://<account>.blob.core.windows.net/<container>/<prefix> \
  --transcript-local-retention 24h \
  --transcript-max-local-bytes 2GiB
```

The Azure syncer writes append blobs, so each byte uploads once. Transcripts are append-only and large (a busy session reaches gigabytes within hours), and re-sending the whole file every interval is how the first version earned "503 The server is busy" from Azure. Before a local file is deleted, the blob is snapshotted server side, which preserves exactly the retired bytes with no upload at all; only a file that was never uploaded is copied the slow way, under `_archive/<path>/<time>-<size>-<hash>.jsonl`. A throttled or failed request is retried with backoff, and one failing file no longer stops the rest of the pass. Uploads are paced at 2 MiB/s by default (`--transcript-azure-max-bytes-per-second`, `0` for no cap). The first backlog upload saturated the host's uplink for hours, and the proxy shares that link: health probes from the tailnet timed out and SSH stalled while gigabytes of transcript went out. Transcripts are background data and the proxy is the product, so the upload yields; the cap still clears more per hour than a busy day of sessions produces. Retention runs before and after the upload pass, because a backlog can occupy the whole interval and a spool that only prunes afterwards keeps growing past its cap the entire time. A file whose blob has not caught up is never retired: the append pass finishes it first.

Both destinations follow the same rules: upload on the background interval, never on the request path, and delete a local file only after the exact bytes exist remotely. The Azure syncer signs its own requests with the storage account key (Shared Key), so the host needs no Azure CLI. A configured destination with no usable credential logs a warning at startup rather than starting quietly and copying nothing.

## Stream to Azure without local files

Name a blob container: `--transcript-azure-container-url https://<account>.blob.core.windows.net/<container>` (or `SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL`) with a create+write SAS in `SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE` (or an account key in `SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE`). When both are set the recorder and `recompress` use the SAS (the key variables are shared with the raw-file syncer and may name another account), and `export`/`verify` use the key. The SAS never needs read, list or delete: every blob name is new.

- **Bodies.** Each agent session gets a segment blob, `bodies/v1/YYYY/MM/DD/HH/<host>/<agent>/<session>/<segment>.zst`: JSON lines of events in independent zstd frames (16 MiB of events each, best level) followed by a seekable-format seek table, staged as 4 MiB blocks while the session runs and committed after 15 idle minutes, one hour, or 256 MiB compressed. Each block carries its Content-MD5, which the service checks; each frame is decoded and compared before it is staged. Bodies are text when they are UTF-8; a request body is a `delta` (copy and insert operations) against one of the session's previous bodies whenever that is smaller, proven to rebuild before it is written, with chains capped at 48 so one call never needs more than that; compressed request bodies (Codex sends zstd) are stored decoded with their encoding and wire SHA-256. Every body carries its SHA-256.
- **Index.** Every model call is one JSON row in `index/v1/YYYY/MM/DD/HH/<host>-<pid>-<n>.jsonl.zst`, written every ten minutes once the segments it points into are committed: time, `client_node`/`client_user`/`client_ip` (tailnet whois, resolved on the writer goroutine and cached; `unknown` when unresolvable), agent, session, provider, upstream, route (`fable-bedrock-primary`, `fable-fallback`, `azure-codex`), `served_by` (from response headers: `bedrock`, `azure`, `anthropic`, `openai`), account and serving account, model, method, path, status, ttfb and duration, input/cached/cache-write/output/reasoning tokens (input is the whole prompt), stop reason, the client's own session and turn ids from its headers (`client_session_id`, `client_turn_id`, for joining to local Claude Code and Codex trajectories) and `session_grouping` (`fallback` when the request named no session), the requested reasoning settings (`thinking_type`, `thinking_display`, `thinking_budget_tokens`, `reasoning_effort`, `reasoning_summary`) and where the response's reasoning went (`thinking_blocks`, visible `thinking_chars`, `thinking_signature_bytes`, `redacted_thinking_bytes`, `reasoning_encrypted_bytes`, `reasoning_summary_chars`; sizes only, nothing is decrypted), request and response SHA-256 and size, and the blob plus byte range of the request (from the first frame its delta chain needs) and of the response. Websocket turns are one row per client message.
- **Bounded.** Events wait in a 256 MiB queue and blocks in a 512 MiB upload backlog; open frames and delta bases are capped at 1 GiB by committing the least active sessions early. Past a cap events are dropped and counted, never waited for; blocks retry with backoff. `/_subrouter/transcript-stats` reports drops, commits, lost segments and backlog.

### Query and export

Query the index in place with DuckDB:

```bash
duckdb -c "INSTALL azure; LOAD azure; CREATE SECRET (TYPE azure, PROVIDER credential_chain, ACCOUNT_NAME '<account>'); SELECT client_node, model, count(*) AS calls, sum(output_tokens) AS output FROM read_json('az://<container>/index/v1/2026/10/*/*/*.jsonl.zst') GROUP BY ALL ORDER BY calls DESC"
```

`subrouter transcripts export --container URL --from 2026-10-15 [--to ...] [--session ID] [--call REQUEST_ID]` rebuilds calls from the index, reading only each row's byte ranges, and writes one JSON line per call (row, request body, response body); `subrouter transcripts verify` checks every rebuilt body against its SHA-256 and fails on any mismatch. Both also replay whole segment files given as arguments. Reading needs a read+list SAS or the account key. `subrouter transcripts recompress --local-dir DIR [--delete]` converts a raw spool written by the local format into segments (deleting each file only after its segments are committed), and `--source URL` converts the old append blobs without touching them; `--dry-run` measures without uploading.
