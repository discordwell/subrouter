# Save whole chats

Off by default. Turned on, the daemon stores **every prompt and every answer in full**. Only what stands in login headers is left out. Do it only where you may keep all of that. There are two ways: files on this machine, which can be copied to a cloud, or straight to Azure with an index of all calls. `subrouter serve --help` has every switch.

## Files on this machine

```bash
subrouter serve --transcripts ~/.subrouter/transcripts
```

For a service it is `sr install-daemon --transcripts <folder>`, or `sudo sr install-systemd --transcripts /var/lib/subrouter/transcripts`.

Each chat becomes a file of JSON lines, `by-agent/<agent>/by-session/<session>.jsonl`, and grows fast. It has the headers without logins, every piece of the bodies, and each message of a WebSocket. Each line names its `agent_type` and `agent_session_id`, and one of Codex also the `codex_session_id` by which Codex has the chat in `~/.codex/sessions`. `http://127.0.0.1:31415/_subrouter/dashboard` shows them in the browser, with the tokens over time. Lists of models, which every Codex asks for all the time, are not written down.

### Copy them to a cloud

The files can be copied to a bucket at Google, to a container at Azure, or to both:

```bash
export SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE=/var/lib/subrouter/transcript-azure-key   # or SUBROUTER_TRANSCRIPT_AZURE_SAS
subrouter serve \
  --transcripts /var/lib/subrouter/transcripts \
  --transcript-gcs-uri gs://bucket/prefix \
  --transcript-azure-url https://<account>.blob.core.windows.net/<container>/<prefix> \
  --transcript-local-retention 24h \
  --transcript-max-local-bytes 2GiB
```

Google works on Google's own machines alone, since the daemon signs in there as the machine. The machine's service account needs `storage.objects.get`, `.list`, `.create` and `.delete` on the bucket, which the role Storage Object User has. Azure takes the storage account's key, or a SAS of the container that may read, add, create and write (`sp=racw`). A server with tenants also has to list and delete there (`sp=racwdl`), or the copies of a deleted tenant's chats stay.

- The copy runs every 5 minutes (`--transcript-gcs-sync-interval`), never on the path of a request, and leaves out a file that was written to in the last 2 minutes. A pass that takes longer than 30 minutes (`--transcript-gcs-sync-timeout`) ends, and the next goes on where it stopped. One file that is refused holds up no other.
- `--transcript-local-retention` and `--transcript-max-local-bytes` delete the oldest files here. A file goes only once every cloud that is set has all of it.
- Nothing in the cloud is written over by another file. A chat that goes on after its file was deleted here begins a new file, and its copy gets a name of its own beside the first: `<session>.<mark>.jsonl`.
- Azure gets each byte once, at 2 MiB/s at most (`--transcript-azure-max-bytes-per-second`, `0` for no cap), since the requests share the line. Google gets a file whole each time that it has grown.
- When a tenant is deleted, their keys, their logins and their files here go first, and then the copies. The log names a cloud that does not answer or refuses, and it is asked again until they are gone.

On a server the words go into the environment file of the service:

```bash
sudo sed -i 's|^SUBROUTER_EXTRA_ARGS=.*|SUBROUTER_EXTRA_ARGS="--transcript-gcs-uri=gs://<bucket>/<prefix> --transcript-local-retention=24h --transcript-max-local-bytes=2GiB"|' /etc/default/subrouter
sudo systemctl restart subrouter
```

## Straight to Azure, with an index of all calls

To keep every call without a file here, write to a container at Azure: `--transcript-azure-container-url https://<account>.blob.core.windows.net/<container>` (or `SUBROUTER_TRANSCRIPT_AZURE_CONTAINER_URL`) with a create+write SAS in `SUBROUTER_TRANSCRIPT_AZURE_SAS_FILE` (or an account key in `SUBROUTER_TRANSCRIPT_AZURE_KEY_FILE`). When both are set the recorder and `recompress` use the SAS (the key variables are shared with the raw-file syncer and may name another account), and `export`/`verify` use the key. The SAS never needs read, list or delete: every blob name is new.

- **Bodies.** Each agent session gets a segment blob, `bodies/v1/YYYY/MM/DD/HH/<host>/<agent>/<session>/<segment>.zst`: JSON lines of events in independent zstd frames (16 MiB of events each, best level) followed by a seekable-format seek table, staged as 4 MiB blocks while the session runs committed as it stands every 5 minutes, and closed after 15 idle minutes, one hour, or 256 MiB compressed. Each block carries its Content-MD5, which the service checks; each frame is decoded and compared before it is staged. Bodies are text when they are UTF-8; a request body is a `delta` (copy and insert operations) against one of the session's previous bodies whenever that is smaller, proven to rebuild before it is written, with chains capped at 48 so one call never needs more than that; compressed request bodies (Codex sends zstd) are stored decoded with their encoding and wire SHA-256. Every body carries its SHA-256.
- **Index.** Every model call is one JSON row in `index/v1/YYYY/MM/DD/HH/<host>-<pid>-<n>-<random>.jsonl.zst`, written every ten minutes once the segments it points into are committed: time, `client_node`/`client_user`/`client_ip` (tailnet whois, resolved on the writer goroutine and cached; `unknown` when unresolvable), agent, session, provider, upstream, route (`fable-bedrock-primary`, `fable-fallback`, `azure-codex`), `served_by` (from response headers: `bedrock`, `azure`, `anthropic`, `openai`), account and serving account, model, method, path, status, ttfb and duration, input/cached/cache-write/output/reasoning tokens (input is the whole prompt), stop reason, the client's own session and turn ids from its headers (`client_session_id`, `client_turn_id`, for joining to local Claude Code and Codex trajectories) and `session_grouping` (`fallback` when the request named no session), the requested reasoning settings (`thinking_type`, `thinking_display`, `thinking_budget_tokens`, `reasoning_effort`, `reasoning_summary`) and where the response's reasoning went (`thinking_blocks`, visible `thinking_chars`, `thinking_signature_bytes`, `redacted_thinking_bytes`, `reasoning_encrypted_bytes`, `reasoning_summary_chars`; sizes only, nothing is decrypted), request and response SHA-256 and size, and the blob plus byte range of the request (from the first frame its delta chain needs) and of the response. Websocket turns are one row per client message.
- **Tenants.** A tenant's calls lie in `tenants/<id>/` of the container, with an index of their own: `--container URL/tenants/<id>` reads them. The daemon can write there and not delete, so when a tenant is deleted, delete that folder yourself; the log says which.
- **Bounded.** Events wait in a 256 MiB queue and blocks in a 512 MiB upload backlog; open frames and delta bases are capped at 1 GiB by committing the least active sessions early. Past a cap events are dropped and counted, never waited for; blocks retry with backoff. `/_subrouter/transcript-stats` reports drops, commits, lost segments and backlog.

Query the index in place with DuckDB:

```bash
duckdb -c "INSTALL azure; LOAD azure; CREATE SECRET (TYPE azure, PROVIDER credential_chain, ACCOUNT_NAME '<account>'); SELECT client_node, model, count(*) AS calls, sum(output_tokens) AS output FROM read_json('az://<container>/index/v1/2026/10/*/*/*.jsonl.zst') GROUP BY ALL ORDER BY calls DESC"
```

`subrouter transcripts export --container URL --from 2026-10-15 [--to ...] [--session ID] [--call REQUEST_ID]` rebuilds calls from the index, reading only each row's byte ranges, and writes one JSON line per call (row, request body, response body); `subrouter transcripts verify` checks every rebuilt body against its SHA-256 and fails on any mismatch. Both also replay whole segment files given as arguments. Reading needs a read+list SAS or the account key. `subrouter transcripts recompress --local-dir DIR [--delete]` brings the files of `--transcripts` into a container (deleting each file only after its segments are committed), and `--source URL` does it from their copies in Azure without touching them; `--dry-run` measures without uploading. The index holds such calls under the day on which they were brought, so give `export` that day as `--to`.
