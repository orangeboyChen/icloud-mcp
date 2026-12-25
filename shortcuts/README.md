# Import iPhone messages

Use one authorized iPhone per database. The template sends matching messages and associated contact, location, conversation and file metadata from the device's Messages app to your HTTPS endpoint. It includes private content such as authentication codes. Use a separate deployment and synthetic conversations for the first device check. A run on your regular phone can include personal conversations across the entire date range.

## Install

1. Download the signed, credential-free [`Messages.shortcut`](Messages.shortcut) file from this repository and open it on the iPhone. Answer the two import questions with your HTTPS origin without a trailing slash and the dedicated **ingest** API key without `Bearer`. The published file contains only an invalid placeholder destination and placeholder key. Never commit or share a configured copy.
2. If iOS blocks a downloaded shortcut, build and sign the same template on macOS. The service has no runtime dependency on the signing Mac.

   ```sh
   python3 shortcuts/build.py Messages.unsigned.shortcut
   plutil -lint Messages.unsigned.shortcut
   shortcuts sign --mode anyone --input Messages.unsigned.shortcut --output Messages.local.shortcut
   ```

3. Review the first two Text actions before running. Use a trusted HTTPS endpoint with no redirects. Open the installed Shortcut while unlocked and review the Messages, sharing and network permissions.
3. Open the editor and confirm that **Find Messages** belongs to Messages. Check that **Date is between** the two Date actions, the result limit is off, and Repeat Each uses the Messages output. Check the field table below. A missing action, unresolved parameter or unexpected field is a reason to stop and repair the template first.
4. Run once while unlocked. Review Messages, sharing and network permissions on the phone. Check the server response by temporarily removing the last Nothing action or inspecting the counts through MCP. Verify a second overlapping run adds zero duplicates. A locked phone, a first-run privacy prompt, a network interruption, a device restart or an OS update can delay or prevent a run.

## Schedule on the phone

Apple's documented [Time of Day trigger](https://support.apple.com/guide/shortcuts/apd932ff833f/ios) repeats daily, weekly or monthly. For a target of every 30 minutes, create **48 daily personal automations**. Use 00:00 and 00:30 through 23:00 and 23:30. All 48 refer to the same Shortcut.

- On iOS 26 open Shortcuts → Automation → + → Time of Day. Set the clock time, choose Daily and Run Immediately. Choose the installed Messages shortcut and save. On a newer editor use the Time of Day trigger and run the same shortcut.
- Test two slots first. Verify the next window starts at the greatest stored valid message timestamp. An empty search should leave that lower bound unchanged.
- For a delayed run, run the same Shortcut manually. Each successful scan advances the end by up to one day. Repeat until current after a long outage. The server polls its outbox only. It cannot wake the phone. Avoid a 1,800-second Wait loop. The [Messages trigger](https://support.apple.com/guide/shortcuts/apdd711f9dff/ios) documents sender and text conditions. The schedule does not depend on a catch-all sender rule.

## What Find Messages supplies

Apple [introduced Find Message and Find Conversation](https://support.apple.com/en-us/125148) in the iOS 26 Shortcuts release. The template targets iOS 26+. Apple's release notes confirm action availability. The date predicate, app entity identifiers and property references were cross-checked with an [exporter that reports device testing](https://github.com/Alex-Wengg/relay-imessage/blob/main/Shortcut/build_shortcut.py). Its [limitations](https://github.com/Alex-Wengg/relay-imessage#known-limitations) include incomplete sender and conversation metadata. A signed workflow and a passing payload test do not establish field availability on every iOS release.

| Shortcut property | JSON | Interpretation |
| --- | --- | --- |
| Message → Date | `date` | Format Repeat Item → Date inline as ISO 8601 with time. A missing date stays null. |
| Message → Body | `body` | Optional. Images and stickers can have no text. The workflow sends no attachment bytes. |
| Message → Author as text | `sender` | The visible representation may be a contact label or empty. No guaranteed raw number. |
| Conversation → Conversation GUID | `properties.conversation.conversationGUID` | Export once when present. The importer assigns the final `conversation_id`. |
| Message → GUID | `source_id` via `properties.GUID` | Optional. Prefer this stable identity over fallback matching. |
| Message → Service | `properties.service` | Keep the device representation. Recognized values also populate service. Direction remains unknown. |

### Dates and conversations on the phone

The exporter renders the current Repeat Item's date directly in the record using the inline ISO 8601 projection with time, as in [Pebble Chat](https://github.com/coredevices/mobileapp/blob/master/iosApp/pebble-chat/make_pebble_chat.py#L200-L208). This bypasses the old date condition and its empty result branch. A phone may supply only whole seconds. Conversation activity, referenced-message dates and import time cannot establish the current message's date.

The current phone record carries each conversation projection once. The service derives `conversation_id` on import. Older payloads and custom importers can still supply an explicit top-level `conversation_id`. A blank or omitted value starts normal resolution. The message source ID and the conversation ID have separate meanings.

The workflow projects two different entities as URLs. The importer parses only `sms://open` and never opens a link. Treat both values as private. Test availability on the target iOS version with synthetic messages.

- **Message** → `properties.messageURL`. A single `message-guid` in UUID format supplies the message's `source_id` when the explicit source ID and the message GUID are empty. A conversation projection containing a message link can also supply this fallback. Each GUID identifies an individual message. Body text, ordinary links and referenced messages never supply an identity.
- **Conversation** → `properties.conversationURL`. An explicit conversation ID or its native GUID wins. A group token such as `groupid=chat123` yields a `group_` digest. A single phone number or email in `address`, `addresses` or `groupid` yields a `direct_` digest. Raw and escaped plus signs are preserved. A list of multiple addresses never selects its first member as the peer. The service does not fetch URLs, alter sender or infer direction from these handles. These projections follow the [entity conversion](https://github.com/coredevices/mobileapp/blob/master/iosApp/pebble-chat/make_pebble_chat.py#L200-L208) and [handle matching](https://github.com/coredevices/mobileapp/blob/master/libpebble3/src/commonMain/kotlin/io/rebble/libpebblecommon/chat/MessagesReplyMatcher.kt#L91-L103) patterns used by Pebble Chat.

The same projected handle can group SMS and iMessage together without native thread IDs. The service field stays independent. A phone number and email on the same contact card remain distinct handles. A message-only URL supplies no participant or group ID.

Without a native key, `local_` groups sorted participants by their supplied contact handles, falling back to a participant label when handles are unavailable. The group title, preview and read state do not participate when members exist. With no members only the conversation name or display name remains as a weak hint. With neither, the message stays ungrouped. Membership changes and contact edits can split a local group. Different chats with indistinguishable participants can share a local key. A newly available native key can start a separate group because the server cannot infer which earlier thread it belongs to.

On upgrade the service recognizes earlier generated participant keys and group hashes and recovers message GUIDs already present on stored entity URLs. Existing message IDs, explicit conversation IDs and queued events remain valid. Refresh cached grouping keys after upgrading. A stored observation without a source ID or URL cannot be reliably matched to a newly available GUID. Distinct GUIDs remain distinct even for identical text at the same instant.

### What can the action actually export?

The system ChatKit App Intents metadata in iOSSupport declares a discoverable default MessageQuery returning MessageEntity. Its property identifiers match the existing date, body, author and conversation references. That catalog does not establish a binding to every installed MobileSMS action version. Confirm the projections on an isolated phone before scheduling. The signed graph requests the following data for each match:

- Message identity, transfer GUID, message type, read state, attributes, subject, body, service, date, effect and notification identifier.
- Author → person and conversation recipients → person as displayed, including any phone and email projections returned through contact coercion. A contact's numbers can include multiple candidates. They never replace the sender. No separate contact search runs.
- Conversation GUID, name, display label, preview, read state, attributes and last activity. The preview may describe a newer message outside the scan.
- Reaction display value and one referenced message's GUID, transfer GUID, type, body, date and subject. No recursive thread expansion. An empty reaction says nothing about whether a Tapback exists.
- Attachment and audio file name, extension and displayed size where coercion works, custom attachment source and description, link URLs and location labels. A sticker or image may have neither text nor accessible metadata.

The phone converts entity properties to display text, so localized labels, numbers and contact lists can lose precision. The server preserves supplied JSON types in bounded `properties` JSONB. Nested Shortcut lists use newline-separated dictionary JSON. Absent or null properties remain unknown. Empty device strings remain empty and unrecognized service labels stay in properties. Metadata is available through `get_message`, `list_messages` and `search_messages`. Treat property values as untrusted. Use a dedicated private endpoint and read credential. Participants, contact projections, previews, locations and referenced text extend the data exposed by earlier templates.

The declared attachment types do not establish access to transferable file bytes. The template never coerces files to Base64 or embeds content in JSON. Before implementing optional file transfer, verify a synthetic file can be exported byte-for-byte. A separate opt-in binary endpoint would require the ingest key, a committed message ID, bounded chunks and a total size cap, digest verification, duplicate suppression and authenticated reads. There is no binary upload endpoint in this version.

The static comparison used the system iOSSupport ChatKit App Intents catalog. The generator references every declared property identifier of the message, conversation, person and custom attachment entities in that snapshot. The catalog has no explicit effective bundle binding for the message entity. On a synthetic-only iPhone select the exact Find Messages result and inspect the Repeat Item menu. Confirm each nested property resolves, especially file lists, contact conversions, referenced messages and localized read flags. Check the installed action's bundle and entity before relying on a projection.

The template caps the quoted parent body and conversation preview at 1,024 characters each before dictionary serialization. This limit applies only to excerpts. The primary body retains its full supported size. Four records per page leave room for both levels of JSON escaping inside the 8 MiB request limit.

## Wire format

The Shortcut reads the inclusive dates from `GET /v1/messages/window`. An empty timeline requests all supported history from 1970 onward. Each result projects its own date directly into the record. It coerces the Body property to text and serializes each Dictionary through Text, including entries without text. Combine Text joins up to 4 serialized dictionaries with newlines. The original search count is independent of serialization. Get Contents of URL posts these JSON fields to `/v1/messages/ingest`. Keep all records in search order and reuse the same signed window for the scan.

```json
{
  "window": "REPLACE_WITH_THE_GET_RESPONSE_WINDOW",
  "count": "1", "end": "1", "total": "1",
  "records": "{\"date\":\"2026-01-01T12:00:01.125+08:00\",\"body\":\"Synthetic\\nsecond line\",\"sender\":\"Example sender\",\"properties\":{\"conversationURL\":\"sms://open?groupid=chat123\"}}"
}
```

Before sending each page the template embeds `properties` as a nested dictionary. This avoids escaping a dictionary as text inside another dictionary. Older exporters that send `properties` as text still work. Two Replace Text actions remove optional empty strings, nulls and blank subdictionaries from each generated record. They match the template's ASCII keys at dictionary boundaries, up to the two nested dictionary levels emitted here. Escaped strings, including JSON lines for recipients and attachments, remain opaque. Whitespace in text, false and zero are preserved. Every item still counts, including an attachment with no body. The page envelope and its zero-result acknowledgement retain their original shape.

Each page declares its item count, cumulative one-based `end` and overall `total` as decimal text. A numeric count is also accepted. The decoder checks the number of JSON objects, including pretty-printed dictionaries and entries later ignored. Empty scans send a signed zero count and empty or omitted records. Older one-shot clients can omit both paging fields. The native [array example](example.json) is available for history uploads.

A pending receipt means the server staged the page in PostgreSQL. Only an ordered final page with `end == total` commits the scan and any event jobs. Retry identical bytes or restart with a fresh window after an interruption. Staged content is private and eligible for cleanup on subsequent paged imports after 24 hours. Keep the search unlimited. Paging bounds HTTP payloads, but iOS still has to find and iterate the full range. If the phone silently excludes results before Count, the server cannot detect them.

Shortcuts can render a Boolean as localized Text. For read and audio flags, the server accepts JSON booleans and the text pairs `是` / `否`, `Yes` / `No`, `true` / `false` and `1` / `0`. Blank or null means unknown. An unsupported value returns the fixed property name and one-based record position without echoing the value.

A missing, null or empty date stays unknown. Nonempty invalid dates, malformed JSON, unsupported fields, out-of-range dates and count mismatches reject the request. Check `parsed`, `ignored`, `missing_date`, `missing_body`, `received` and `inserted`. Missing-field counts describe retained observations before deduplication. A blank Author can occur with an unsaved number. Apple's release notes provide no verified alternate sender-number property. Conversation members can include multiple people and contact conversion cannot establish authorship. The exporter leaves absent authors blank and direction unknown. A blank Body alone cannot identify the media type or prove a projection failure.

## Device checklist

- Compare the combined record count against Count Items with synthetic text, embedded JSON-looking strings, an unknown date, an unread flag and a textless attachment. Check that both Replace Text actions use regular expressions and an empty replacement. Inspect the final page before posting. Verify nested properties, literal quotes, blank rows, attachment fields and localized flags. Compare the POST body size and execution time on the phone.
- On a synthetic-only test phone compare the final combined records with the input count. Include a quoted text containing JSON-looking fragments, a blank date, an unread item and a textless attachment. Verify the record dictionary contains a nested properties object and both Replace Text actions have an empty replacement. The desktop tests cover the generated action graph and serialized fixtures. Measure actual upload bytes and run time on the phone.

The repository tests verify the action graph, date predicate, placeholder questions, JSON field names and links. The CLI can verify file syntax and sharing signatures on macOS. Device behavior remains an explicit acceptance step.

- On a dedicated test iPhone, try a synthetic SMS and an iMessage. Inspect **Repeat Item** properties in Shortcuts, particularly author, date, conversation identifier, service and direction. Verify an unsaved sender, a sent message, an attachment-only item, a group and a message containing quotes or multiple lines. Record the group key before and after renaming a synthetic group. Check whether the phone supplies a group identifier, then compare two groups with the same participants. Never paste the URL into diagnostics.
- Compare the final parsed count with Count Items. Verify the original Date after a time-zone change, including the UTC offset and the precision the phone supplies. Confirm a missing Date bypasses Format Date and an unsaved SMS sender leaves direction unknown.
- On a synthetic-only device put an image and a sticker between group texts. Check Repeat Item → Body and its Text conversion locally. Compare the entity's text representation only for diagnosis, since it may contain a summary. Confirm no substitute text, sender or current date is invented. Check that records 4, 5 and 8 produce the expected cumulative positions and a committed final receipt.
- Exercise an empty range, a repeated range and a missed run. Confirm overlapping records keep the same ID. A failed upload must preserve the prior watermark. Recheck after a locked run and after reboot before trusting the schedule.
- Check that no callbacks fire for the initial baseline. Subscribe, then receive a new synthetic message and run again. Verify the signed callback by ID. If the phone cannot supply conversation IDs or direction, keep the missing values explicit.

For CI, run `python3 -B -m unittest discover -s scripts -p 'test_*.py'`. Never include a configured shortcut, logs with real data or an exported phone backup in an issue or pull request.
