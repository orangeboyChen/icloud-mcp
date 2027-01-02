# MCP event callbacks

This implements the MCP Events extension used by Relay. Enable it with `MCP_EVENTS_ENABLED=true`. The service advertises `capabilities.events` during `initialize` and `server/discover` and serves `events/list`, `events/subscribe` and `events/unsubscribe` on authenticated `POST /mcp`. Each call needs a JSON-RPC ID, the read API key and JSON content type. Make only trusted clients subscribers.

## Negotiate a subscription

Call `events/list` with `{}`. The event `message.received` accepts empty arguments and delivers webhooks. Discovery describes its payload. Send a subscription like this, replacing the URL and signing key locally:

```json
{
  "jsonrpc": "2.0",
  "id": 3,
  "method": "events/subscribe",
  "params": {
    "name": "message.received",
    "arguments": {},
    "delivery": {
      "mode": "webhook",
      "url": "https://receiver.example.invalid/messages",
      "secret": "whsec_REPLACE_WITH_STANDARD_BASE64"
    },
    "ttlMs": 3600000
  }
}
```

Use the `whsec_` prefix followed by standard base64 encoding of 24–64 random bytes. Keep that secret separate from both HTTP keys. The callback first receives a signed JSON object `{"type":"verification","challenge":"…"}`. Verify it and return a 2xx response with `{"challenge":"…"}` echoing the challenge in at most 4096 bytes. A failed verification rejects the subscription. The returned `id` belongs to the read credential, event and exact URL. Repeat the request before `refreshBefore` to renew. The maximum and default lifetime are 24 hours. Changing the secret or renewing an expired subscription requires fresh verification. Send `events/unsubscribe` with the same name, arguments and delivery URL to remove it. Requests for cursor replay are rejected. A new subscription starts at verification time.

## Verify a delivery

Use the decoded signing secret to compute HMAC-SHA256 over `webhook-id`, a dot, `webhook-timestamp` (Unix seconds), a dot and the **unmodified request body**. Compare the base64 result against the `v1,` entry in `webhook-signature` in constant time. Reject stale timestamps, validate the `X-MCP-Subscription-Id` on deliveries, and persist the event ID before acknowledging. A verification request precedes the subscription response.

```json
{
  "eventId": "evt_synthetic",
  "name": "message.received",
  "timestamp": "2026-01-01T00:30:11Z",
  "data": {
    "message_id": "msg_0000000000000000000000000000000000000000000000000000000000000000",
    "message_time": "2026-01-01T00:12:31Z"
  },
  "cursor": null
}
```

The timestamp records server observation. The nested time comes from the phone. Initial full history, unsigned archives, undated items, duplicate inserts and unfinished pages are silent. A signed delta can enqueue newly inserted messages dated at or after the subscription start and at most 48 hours old. Known outgoing rows are excluded. Unknown direction qualifies, so check direction and service through `get_message` when an inbound SMS is required.

Every replica consumes committed jobs with PostgreSQL `FOR UPDATE SKIP LOCKED`. A delivery has a stable event ID across attempts. Delivery is at least once within a bounded retry period. Network failures, 408, 429 and 5xx retry after 1, 2, 4, 8 and 16 minutes. A 410 removes that subscription. Other HTTP statuses finish the job. Jobs expire after 24 hours or when their subscription disappears, expires or changes secret. Process crashes can cause redelivery. Deduplicate by `eventId` and reconcile with `list_messages` after outages. The MCP key digest binds subscriptions across replicas. Renew subscriptions with the new credential after rotating it.

## Network boundary

Use an HTTPS hostname and a path. By default, only the default HTTPS port is accepted. Set `MCP_EVENTS_CALLBACK_ORIGINS=https://receiver.example,https://agent.example:54443` to restrict delivery to a comma-separated list of exact HTTPS origins and permit explicitly listed nondefault ports. Origin entries do not include paths, credentials, queries, or fragments. No IP literals, user information, fragments or redirects. With no explicit callback origins, every resolved address must be public by default. `MCP_EVENTS_ALLOWED_CIDRS` adds comma-separated trusted CIDRs for internal networks. The dialer checks all returned addresses, pins a validated IP and retains hostname verification. CIDRs expand the trust boundary. Limit egress to the intended receiver and restrict database access because the service must recover signing secrets to retry deliveries.

Explicit administrator-configured `MCP_EVENTS_CALLBACK_ORIGINS` origins may resolve to ordinary private LAN addresses (RFC1918 IPv4 or IPv6 ULA). Each exact HTTPS hostname and effective port is checked before DNS resolution, each selected IP is validated, TLS verifies the original hostname, and redirects are refused. Loopback, link-local and other special addresses are not enabled by this policy. With no explicit origins the legacy public-address policy is unchanged. Only configure origins controlled and trusted by the operator.

## Calendar changes

With both Calendar credentials and `MCP_EVENTS_ENABLED=true`, subscribe to
`calendar.changed` with the same signed webhook procedure and empty arguments.
The calendar subscription is independent of `message.received`, even when both
use the same URL. Its payload contains only identifiers and the operation:

```json
{
  "eventId": "evt_synthetic",
  "name": "calendar.changed",
  "timestamp": "2026-04-01T12:00:00Z",
  "data": {
    "calendar_id": "synthetic-calendar",
    "event_id": "synthetic-event",
    "operation": "updated"
  },
  "cursor": null
}
```

The operations are `created`, `updated`, and `deleted`. Look up created or
updated events with `get_event`. A change to a recurring series or one of its
exceptions identifies the stored series resource. A resource moved between
calendars can appear as a deletion and a creation.

The service waits five minutes between successful polls by default, including
when watching changes made outside MCP. Set `ICLOUD_CALDAV_SYNC_INTERVAL` to a
Go duration of at least `1m` to change the interval. Replicas sharing PostgreSQL
coordinate one polling round per Apple Account. The worker reuses the discovered
calendar list for up to 15 minutes. If iCloud returns HTTP 429 or 503, the worker
ends the round and honors `Retry-After` as a minimum delay. Repeated failures
increase the retry interval exponentially with jitter. Cooldowns survive worker
restarts.

The first successful sync of each calendar establishes
a silent baseline. During sync, each completed page saves a staging token
and inventory in PostgreSQL. A later poll can resume from that page after a
failure, deadline or worker restart. The worker gives other calendars a turn
before returning to a paginated calendar and resumes with the interrupted
calendar after a round deadline.

Only a completed inventory replaces the committed checkpoint and queues
callbacks, in the same transaction. Replicas share the checkpoint and only
one commits each revision. An expired token starts a fresh staged inventory
while retaining the last committed state for comparison. Removing access to
a whole calendar does not publish deletions for its contents.

Timestamps reflect when the service observed the change. Several edits between
checks can collapse into one update, and an event created and removed between
checks may never become visible. There is no subscription replay. Keep the
subscription renewed and use `list_events` or `get_event` to reconcile after a
receiver outage. Synthetic fixtures verify the protocol and delivery behavior.
A live Apple account is required to verify behavior against Apple's servers.
