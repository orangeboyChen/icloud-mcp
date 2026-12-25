# Message callbacks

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

The timestamp records server observation. The nested time comes from the phone. Import runs are scheduled on the phone. Eligible messages must be new database inserts inside a signed delta window, timestamped at or after the subscription start, at most 48 hours old, and not known to be outgoing. The Shortcut has limited direction metadata. Unknown rows qualify, so consumers requiring a confirmed inbound SMS must check `direction` and `service` with `get_message`. An unsigned history import, the first successful window, a duplicate or a subscription renewal cannot replay existing messages.

Every replica consumes committed jobs with PostgreSQL `FOR UPDATE SKIP LOCKED`. A delivery has a stable event ID across attempts. Delivery is at least once within a bounded retry period. Network failures, 408, 429 and 5xx retry after 1, 2, 4, 8 and 16 minutes. A 410 removes that subscription. Other HTTP statuses finish the job. Jobs expire after 24 hours or when their subscription disappears, expires or changes secret. Process crashes can cause redelivery. Deduplicate by `eventId` and reconcile with `list_messages` after outages. The MCP key digest binds subscriptions across replicas. Renew subscriptions with the new credential after rotating it.

## Network boundary

Use an HTTPS hostname, default port, and a path. No IP literals, user information, fragments or redirects. Set `MCP_EVENTS_CALLBACK_HOST` to an exact hostname to restrict destinations. By default every resolved address must be public. `MCP_EVENTS_ALLOWED_CIDRS` adds comma-separated trusted CIDRs for internal networks. The dialer checks all returned addresses, pins a validated IP and retains hostname verification. CIDRs expand the trust boundary. Limit egress to the intended receiver and restrict database access because the service must recover signing secrets to retry deliveries.
