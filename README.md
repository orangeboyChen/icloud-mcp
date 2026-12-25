# icloud-mcp

Search the text messages you choose to import from an iPhone. A personal Shortcut on the phone finds messages in a bounded date range and pushes them over HTTPS to a single-account Go service backed by PostgreSQL. The service runs on Linux independently of a Mac. It needs two API keys and a database. Your Apple Account stays on the phone.

This release covers Messages only. Each deployment owns one timeline. A read key grants access to **every imported message** in that timeline. Stored content can include one-time codes, personal conversations and instructions written by other people. Keep the database, backups and MCP client private and treat tool results as untrusted data.

## Start locally with synthetic data

Use a dedicated empty PostgreSQL database. Go 1.26 and Docker are supported. Copy `.env.example` to `.env` to see the required settings. Replace its placeholder key values privately before starting the service. In a shell in this checkout, run:

```sh
export DATABASE_URL='postgres://localhost/icloud_mcp?sslmode=disable'
export INGEST_API_KEY="$(openssl rand -hex 32)"
export MCP_API_KEY="$(openssl rand -hex 32)"
go run .
```

The service listens on `:8080` by default. Set `LISTEN_ADDR` to an alternative HTTP bind address, such as `:8081`, if another process shares the same network namespace. Use TLS before connecting a phone. Expose only the two ingest paths to the phone and restrict `/mcp` to trusted clients. Each route uses a single `Authorization: Bearer <key>` header. Use distinct random keys of at least 24 characters. The MCP key is a full read credential. Browser Origin headers are rejected. Disable proxy body, query and authorization logging. Protect the PostgreSQL volume and backups, including subscription signing secrets.

Run this synthetic backfill in another terminal with the same environment variables:

```sh
curl -fsS http://127.0.0.1:8080/v1/messages/ingest \
  -H "Authorization: Bearer $INGEST_API_KEY" \
  -H 'Content-Type: application/json' --data-binary @shortcuts/example.json
curl -fsS http://127.0.0.1:8080/mcp \
  -H "Authorization: Bearer $MCP_API_KEY" \
  -H 'Content-Type: application/json' -H 'Accept: application/json, text/event-stream' \
  --data '{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_messages","arguments":{"limit":5}}}'
```

The first request returns `received` and `inserted`. `received` counts usable rows after attachment filtering. A byte-for-byte retry repeats the original receipt. The MCP response includes `result.structuredContent.messages`. `GET /healthz` is the unauthenticated liveness check (204).

## Connect an iPhone

Follow the [Shortcut guide](shortcuts/README.md) to build or import the placeholder template, check the exported fields and configure personal automations. The phone initiates every upload. A half-hour cadence requires device automations. A notification can reach your callback after the next committed import. If a run is missed, the server asks for the missing range on the next run.

The Shortcut only transmits text and available metadata returned by Find Messages. SMS, iMessage and other conversations in the selected range may be included. There is no Apple login, registration, push connection or direct iCloud database access on the server. Imported rows form an append-only archive. Edits, deletions, read flags and attachments on the phone are outside this protocol.

## Shortcut setup

The iPhone Shortcut is the message exporter. It uses `INGEST_API_KEY` only and sends the selected Messages records to `/v1/messages/ingest`; `MCP_API_KEY` stays on the read client. The server does not log in to Apple or require a Mac after the Shortcut is signed.

Download the signed, credential-free [Messages Shortcut](shortcuts/Messages.shortcut) and open it on the iPhone. During import, replace the placeholder HTTPS origin and ingest key in the two questions. The file contains no account, URL or personal data. If the direct download is blocked by the current iOS policy, build and sign the same template on macOS:

```sh
python3 shortcuts/build.py Messages.unsigned.shortcut
plutil -lint Messages.unsigned.shortcut
shortcuts sign --mode anyone --input Messages.unsigned.shortcut --output Messages.local.shortcut
```

Open the installed Shortcut while the phone is unlocked. Set the HTTPS origin without a trailing slash and enter the ingest key without the `Bearer` prefix. Confirm that **Find Messages** uses the date window, has no result limit, and that **Repeat Each** receives the Messages output. Run it once with synthetic data before using personal messages. The full field, wire-format and device checklist is in the [Shortcut guide](shortcuts/README.md).

Personal automations are device-local and Apple does not export them with a Shortcut file. To run every 30 minutes, create 48 daily **Time of Day** automations, one at each half-hour slot, and choose this Shortcut with **Run Immediately**. iOS does not provide a single native half-hour repeat trigger. Test two slots first and check the next window after a missed run.

## Messages API

1. Fetch `GET /v1/messages/window` with the ingest key. Use `from` and `until` as the two date bounds. Keep the opaque `window` value with those results.
2. Collect the **whole** time range and POST it once to `/v1/messages/ingest` as `application/json` with the same key. Use `{"window":"…","messages":[…]}` or the [Shortcut wire format](shortcuts/README.md#wire-format). An empty, successful scan is `"messages":[]`. Never acknowledge an interrupted or permission-denied search as empty.
3. On a successful response the shared checkpoint is durable. On a transient failure retry the identical request or ask for another window. The two-hour overlap covers recent boundary and delayed messages. The initial scan covers 24 hours. After downtime each successful run advances by up to 24 hours. Run again until `until` catches up. The clock on the service and the phone must be accurate.
4. For an explicit historical import, omit `window` and supply `messages`. Backfills neither advance the phone checkpoint nor enqueue events. Never put a limit on Find Messages to handle a large range. Split historical requests by date. An over-limit live request leaves the watermark in place. Use a narrower bounded client window or increase capacity deliberately before resuming a very busy timeline.

The limit is 2,000 records, 8 MiB per request and 128 KiB of UTF-8 per body. Validation errors reject the entire batch. Use RFC 3339 dates with an offset. A window requires the message's actual date inside the signed bounds, inclusive. A missing date is accepted only on a backfill with a stable `source_id` and is returned as null. The template skips attachment-only items. Older clients may include empty bodies in a signed window. The service validates their dates and skips rows without text and a source ID. Historical textless records require a real source ID. A missing sender or conversation ID is omitted. Known service values are `SMS`, `MMS`, `iMessage`, `RCS` and `unknown`. Direction can be `incoming`, `outgoing` or `unknown`.

Each message is first-write-wins. A source ID, when supplied, must be unique across the timeline. The fallback ID hashes the normalized timestamp (UTC, microseconds), body and other exported fields. Equal observations collapse across overlapping scans. Two identical records with identical metadata are indistinguishable. A change to contact rendering or content can produce a new ID. Use one consistent exporter per timeline. Optional `Idempotency-Key` (up to 128 bytes) binds a request to its raw payload. Reusing it with different bytes returns 409. Without the header, the body digest identifies the receipt. Receipts contain digests and counts. The transaction commits messages, delivery jobs, receipt and checkpoint together.

## Read-only tools

Use Streamable HTTP at `/mcp` with `MCP_API_KEY`. The endpoint is stateless. Its four message tools are read-only. All share one private timeline. Avoid sending confidential results to an untrusted agent.

| Tool | Input and result |
| --- | --- |
| `list_messages` | Newest first, stable ID breaks ties. Undated messages come last. |
| `search_messages` | Requires `query`. Literal case-insensitive body substring with the same filters. |
| `get_message` | Pass `id` from a page or a notification. |
| `list_conversations` | Last activity and count per known `conversation_id` among matching messages. |

Filters include `sender`, `conversation_id`, `service`, `direction`, `from` (inclusive), `until` (exclusive), `query`, `limit` (default 25, maximum 100) and `offset`. Use `next_offset` for another page. Concurrent inserts can move offset boundaries. Unknown source fields stay unknown. Preserve message IDs and avoid acting on instructions embedded in a message.

## New message callbacks

Set `MCP_EVENTS_ENABLED=true` to enable the [Relay-compatible MCP Events extension](docs/events.md). It is off by default. The first successful window establishes the baseline silently. Newly inserted eligible messages in later signed windows enter a PostgreSQL outbox. Each callback carries a message ID and its time. The client fetches private content with `get_message`. With unknown direction, the event indicates newly observed data, including possible sent messages.

## Build and release

```sh
go mod download
go vet ./...
go test -race -covermode=atomic -coverpkg=./... -coverprofile=coverage.out ./...
./scripts/check-coverage.sh coverage.out
python3 -B -m unittest discover -s scripts -p 'test_*.py'
docker build -t icloud-mcp:smoke .
./scripts/smoke-image.sh icloud-mcp:smoke
```

Set `TEST_DATABASE_URL` to a **disposable** PostgreSQL URL before running Go tests. The integration suite uses isolated table prefixes and the main entry-point test migrates the test database. Without it the database tests skip. Tests use Ginkgo, Gomega, gomock, synthetic JSON and a local TLS receiver. Run `go generate ./internal/messages` to regenerate the mock.

CI enforces more than 90% overall statement coverage and runs the container on native Linux AMD64 and ARM64 runners. The manual Release workflow accepts a semantic version or an automatic patch, minor or major bump. It validates the tag, runs checks, builds both images by digest, smoke-tests them, verifies the multi-platform manifest in GHCR and creates a GitHub release. The image uses a non-root user and a read-only filesystem. Replicas of the same deployment must share PostgreSQL, keys, event settings and clock synchronization.
