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

The response counts parsed items, ignored items without sufficient identity, accepted observations (received), missing bodies and dates among accepted rows, and inserts. An identical retry returns the original receipt. Inspect `result.structuredContent.messages` in MCP. The unauthenticated liveness check is `GET /healthz` (204).

### Which messages did this sync add?

A successful final POST returns a numeric `batch_id` alongside `inserted`. A staged page has no batch number. The final number covers every page committed together. Older Shortcuts can continue to parse the numeric receipt. The ingest credential receives only counters and a batch number. Reading the actual messages requires the independent MCP credential.

With `list_messages`, use these arguments for the last committed import:

```json
{"batch_id":"latest","limit":25}
```

The page returns the resolved `batch_id` as a decimal string, including when the scan inserted zero rows. Use that string with `next_offset` as the next `offset` to keep reading the same batch during concurrent imports. For example, if the receipt says `"batch_id":42`, use `{"batch_id":"42","offset":25}`. Each row belongs only to its first successful insert. A replay returns the saved receipt without moving `latest`. A distinct completed import with only duplicates or zero records becomes an empty latest batch. Imports before this feature have no recoverable membership. Until the first new commit, `latest` returns an empty list without a batch number.

Both `list_messages` and `search_messages` accept `ids`, an array of 1 to 100 stable message IDs from prior results or callbacks. IDs are matched as a set and combined with other filters by intersection. Missing IDs yield no rows. Normal date ordering and pagination still apply. Results reflect insertion membership regardless of the message timestamp. A batch can contain historical messages or sent messages. Neither filter starts a subscription.

## Connect an iPhone

Follow the [Shortcut guide](shortcuts/README.md) to build or import the placeholder template, check the exported fields and configure personal automations. The phone initiates every upload. A half-hour cadence requires device automations. A notification can reach your callback after the next committed import. If a run is missed, the server asks for the missing range on the next run.

The shared Shortcut filters on the phone before counting and paging. It sends direct messages regardless of body text from five-digit or 106-prefix numbers and optional exact short codes or landlines. Blank messages without a message ID need a dated transfer identifier. The phone sends only its SHA-256 digest as media metadata and counts unresolved cases locally. The body can include one-time codes. Replace any older automation to apply these rules. Previously imported records remain accessible and the server API still supports custom clients.

## Shortcut setup

The iPhone Shortcut is the message exporter. It uses `INGEST_API_KEY` only and sends the selected Messages records to `/v1/messages/ingest`; `MCP_API_KEY` stays on the MCP client. Messages import works independently of any CalDAV login and runs without a Mac after the Shortcut is signed.

Download the signed, credential-free [Messages Shortcut](shortcuts/Messages.shortcut) and open it on the iPhone. During import, replace the placeholder HTTPS origin and ingest key and set the optional number allowlist in the third question (default `OFF`). The fourth question enables local counters and last-page status for manual checks. Leave it at `OFF` for automation. The template searches the last seven days on an empty timeline, then resumes from the latest stored message even after longer gaps. If the direct download is blocked by the current iOS policy, build and sign the same template on macOS:

```sh
python3 shortcuts/build.py Messages.unsigned.shortcut
plutil -lint Messages.unsigned.shortcut
shortcuts sign --mode anyone --input Messages.unsigned.shortcut --output Messages.local.shortcut
```

Open the installed Shortcut while the phone is unlocked. Set the HTTPS origin without a trailing slash and enter the ingest key without the `Bearer` prefix. Confirm that **Find Messages** uses the date window, has no result limit, and that **Repeat Each** receives the Messages output. Run it once with synthetic data before using personal messages. The full field, wire-format and device checklist is in the [Shortcut guide](shortcuts/README.md).

Personal automations are device-local and Apple does not export them with a Shortcut file. To run every 30 minutes, create 48 daily **Time of Day** automations, one at each half-hour slot, and choose this Shortcut with **Run Immediately**. iOS does not provide a single native half-hour repeat trigger. Test two slots first and check the next window after a missed run.

## Messages API

1. Fetch `GET /v1/messages/window` with the ingest key. Use `from` and `until` as the two date bounds. Keep the opaque `window` value with those results.
2. Search the entire inclusive range without a result limit. POST JSON to `/v1/messages/ingest` with the ingest key. Use `{"window":"…","messages":[…]}` for a single request or the [paged Shortcut format](shortcuts/README.md#wire-format). Only report an empty scan when the search completed successfully.
3. Each GET starts at the greatest stored non-null message date at or before the request time and ends at that time, in UTC with microsecond precision. With no eligible message, the default is 1970-01-01 UTC, the earliest supported date. There is no daily cap. Empty scans, undated records and retries cannot move the boundary. Distinct IDs at the boundary are accepted. For late arrivals older than the latest message, run an explicit history import.
4. Omit `window` and supply `messages` for silent history imports. Their dated messages also participate in the next maximum. Import a complete archive oldest first before switching to live scans. A phone search may omit data while locked or offline. Only the phone can verify the completeness of the source.

Each POST accepts up to 2,000 records and 8 MiB, including JSON escaping. Each body allows 128 KiB of UTF-8. An oversized row or invalid field rejects the page. Supply RFC 3339 timestamps with offsets inside the inclusive signed range when known. Missing dates remain null and are ineligible for events. A source ID identifies a record independently. Otherwise the exporter needs two of three attributes — a date, text and a peer (sender or conversation). The signed importer counts insufficient identities in `ignored`. Repeated identical undated messages to the same peer and textless messages with identical metadata may collapse. A missing sender conveys no direction. A missing conversation ID excludes the row from grouped results.

Omitted `properties`, JSON null, the text `"null"` and empty text all mean unavailable metadata. Optional `properties` is a JSON object or the Shortcut's JSON dictionary rendered as text. It accepts up to 64 KiB, six levels of nesting, 64 keys per object, 96 bytes per key, 128 items per list and 8 KiB per string. Keep extensions inside this object. The service validates core fields strictly. The stored JSONB is available through the read tools. See the [field projections and limitations](shortcuts/README.md#what-can-the-action-actually-export).

Logs report readiness, requested bounds, validation categories, item positions, counts, event negotiation and delivery status. Health checks are quiet. For a 400, use the category and one-based item index locally with synthetic fixtures. A mismatch between the declared count and dictionary count rejects the page. The validation path excludes request values and parser diagnostics from errors. A partial receipt has `pending:true`. Only the final response reports committed inserts.

For conversations the importer prefers an explicit ID, a native conversation GUID or a projected Messages group identifier or single peer handle. If only participants are available, changing the group title preserves the local key. Two groups with identical participants may coincide without a native identifier. Review the [grouping and upgrade behavior](shortcuts/README.md#dates-and-conversations-on-the-phone) before relying on a derived ID.

Each message is first-write-wins. A source ID, when supplied, must be unique across the timeline. The fallback ID hashes the normalized timestamp (UTC, microseconds), body and other exported fields. For dated messages without text or a source ID, the fallback also includes available attachment, audio, custom attachment, link and location metadata, even with a known peer. Read flags and recipient lists do not affect the ID. Equal observations collapse across overlapping scans. Two identical records with identical metadata are indistinguishable. A change to contact rendering or content can produce a new ID. Use one consistent exporter per timeline. Optional `Idempotency-Key` (up to 128 bytes) binds a request to its raw payload. Reusing it with different bytes returns 409. Without the header, the body digest identifies the receipt. Stored receipts contain digests, counts and a batch number for completed imports. The transaction commits messages, delivery jobs, receipt and checkpoint together.

## Read-only tools

Use Streamable HTTP at `/mcp` with `MCP_API_KEY`. The endpoint is stateless. Its four message tools are read-only. All share one private timeline. Avoid sending confidential results to an untrusted agent.

| Tool | Input and result |
| --- | --- |
| `list_messages` | Newest first, stable ID breaks ties. Undated messages come last. |
| `search_messages` | Requires `query`. Literal case-insensitive body substring with the same filters. |
| `get_message` | Pass `id` from a page or a notification. |
| `list_conversations` | Last activity and count per known `conversation_id` among matching messages. |

For a URL-derived direct chat, message and conversation results include `peer`, the normalized phone number or email. Use `list_messages` with `{"peer":"00001234567890123456"}` to read that thread in both directions. Numeric service handles remain strings, including leading zeros. The filter uses the existing conversation index. It does not search a contact card or infer the sender. Native and explicit conversation IDs remain directly queryable with `conversation_id`.

Filters include `sender`, `peer`, `conversation_id`, `service`, `direction`, `from` (inclusive), `until` (exclusive), `query`, `limit` (default 25, maximum 100) and `offset`. Use `next_offset` for another page. Concurrent inserts can move offset boundaries. Unknown source fields stay unknown. Preserve message IDs and avoid acting on instructions embedded in a message.

## New message callbacks

Set `MCP_EVENTS_ENABLED=true` to enable the [MCP Events extension](docs/events.md). By default it is off. Initial history is silent. Eligible new inserts from subsequent signed deltas create transactional delivery jobs. Unknown direction may include sent messages.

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

## iCloud Calendar

Calendar tools use Apple iCloud CalDAV over HTTPS from the service. They work on
Linux without a running Apple device. Enable two-factor authentication on the
Apple Account and generate an [app-specific password](https://support.apple.com/en-us/102654).
In K3s, inject `ICLOUD_CALDAV_ACCOUNT` and `ICLOUD_CALDAV_APP_PASSWORD` from a
Kubernetes Secret using `secretKeyRef`. Keep the Secret outside source control.
Allow HTTPS egress to `caldav.icloud.com` and the iCloud CalDAV shard discovered
for the account (`p<number>-caldav.icloud.com`). For iCloud in mainland China,
also allow `caldav.icloud.com.cn` and the discovered
`p<number>-caldav.icloud.com.cn` shard. Use HTTPS on port 443.
This integration uses private
CalDAV collections. Published webcal/ICS links only provide a read-only feed.

Use the existing `MCP_API_KEY` at `/mcp`. A holder of that key can read calendars
and make changes within the account's privileges. Missing Calendar credentials
produce a configuration error when a Calendar tool is used. Messages continue
to use their existing Shortcuts and ingest configuration.

1. Call `list_calendars` to get a `calendar_id` and the available write privileges.
2. Call `list_events` with that ID, `start: "2026-04-01T00:00:00Z"` and
   `end: "2026-04-08T00:00:00Z"`. Use `search_events` with the same arguments
   plus `query: "planning"` for a literal title, description or location match.
   Both tools return individual occurrences in actual start order, up to 100
   per page. Keep the same query and pass the returned `next_offset` as
   `offset` to read the next page. Each page re-queries iCloud, so intervening
   edits can shift page boundaries. The query can span at most 93 days and
   match up to 100 resources or 1,000 occurrences. Narrow the range on a
   limit error. Pass an IANA `timezone` to interpret
   all-day and floating times across DST. The default is the fixed UTC offset
   of `start`. Results include UTC `start` and `end` and the expanded
   iCalendar values. The `event_id` and `etag` identify the stored resource
   and can repeat across occurrences. Each result has its own
   `occurrence_id`, with the original `recurrence_id` from the server when
   present.
3. Call `get_event` with the calendar and event IDs for the original resource.
   A recurring result contains its stored series and exceptions, with the
   original iCalendar dates and TZIDs. Recurring instances are read-only.
4. Call `create_event` with the calendar ID, a unique `request_id`, `title` and
   `dates`. For an all-day event, use
   `{"start":"2026-04-01","end":"2026-04-02","all_day":true}`, with an exclusive
   end date. For timed events, pass RFC3339 instants with explicit offsets.
   An optional IANA `timezone` validates both offsets against DST. The service
   stores newly specified timed dates in UTC. Optional fields include
   `location`, `description` and `reminder_minutes`.
5. Call `update_event` with both IDs, the current `etag` and only the fields
   to change. Omit `dates` to preserve the existing date properties. Set
   `reminder_minutes` to `-1` to clear display alarms. Call `delete_event` with
   both IDs and the current `etag` when the user authorizes deletion. Refresh
   the event after a version conflict or a successful write without a new ETag.

Reusing a creation request ID prevents duplicate writes to an existing resource.
A repeated successful creation may return a conflict. List events to recover it.
Writes are limited to standalone events without organizers or attendees. Moving
events between calendars, editing series or exceptions, and invitations are
outside the current tool set.

Set `MCP_EVENTS_ENABLED=true` with the Calendar credentials to enable
[`calendar.changed` subscriptions](docs/events.md#calendar-changes). On Linux,
the service syncs each visible calendar with iCloud every five minutes by default
and queues
signed webhooks for observed event creations, updates and deletions, including
changes from iPhone, Mac, iCloud.com or the MCP write tools. It uses the same
PostgreSQL database and callback policy as Messages. Set
`ICLOUD_CALDAV_SYNC_INTERVAL` to override the polling interval.

The implementation uses WebDAV discovery, CalDAV date queries and conditional
writes from [RFC 4791](https://datatracker.ietf.org/doc/html/rfc4791). The
`go-ical` parser/encoder keeps properties and components during edits. Tests
exercise the MCP HTTP transport against a synthetic TLS CalDAV server, without
using a live Apple account.
