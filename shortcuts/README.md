# Import iPhone messages

Use one authorized iPhone per database. The template sends matching text messages from the device's Messages app to your HTTPS endpoint. It includes private content such as authentication codes. Use a separate deployment and synthetic conversations for the first device check. A run on your regular phone can include personal conversations across the entire date range.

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
- Test with two slots first. Run once while locked, then check the last successful `until` by fetching a new window and comparing its `from` with that prior end minus two hours. Review any on-device prompts before creating the other slots. Personal triggers belong to the device. The file contains no scheduled or message-received automation.
- For a delayed run, run the same Shortcut manually. Each successful scan advances the end by up to one day. Repeat until current after a long outage. The server polls its outbox only. It cannot wake the phone. Avoid a 1,800-second Wait loop. The [Messages trigger](https://support.apple.com/guide/shortcuts/apdd711f9dff/ios) documents sender and text conditions. The schedule does not depend on a catch-all sender rule.

## What Find Messages supplies

Apple [introduced Find Message and Find Conversation](https://support.apple.com/en-us/125148) in the iOS 26 Shortcuts release. The template targets iOS 26+. Apple's release notes confirm action availability. The date predicate, app entity identifiers and property references were cross-checked with an [exporter that reports device testing](https://github.com/Alex-Wengg/relay-imessage/blob/main/Shortcut/build_shortcut.py). Its [limitations](https://github.com/Alex-Wengg/relay-imessage#known-limitations) include incomplete sender and conversation metadata. A signed workflow and a passing payload test do not establish field availability on every iOS release.

| Shortcut property | JSON | Interpretation |
| --- | --- | --- |
| Message → Date | `date` | Original message date formatted using `yyyy-MM-dd'T'HH:mm:ss.SSSXXXXX`. Never substitute the scan time. |
| Message → Body | `body` | An empty body is skipped by the template before formatting or counting. |
| Message → Author as text | `sender` | The visible representation may be a contact label or empty. No guaranteed raw number. |
| Conversation → Conversation GUID | `conversation_id` | Optional, can be empty. Unknown conversations are omitted from grouped results. |
| Service, direction, persistent message GUID | omitted | Service and direction become `unknown`. The server derives a fallback ID. It does not infer SMS vs iMessage, sent vs received, or the sender from colors, phone numbers or display names. |

If your version lacks a property, remove the corresponding optional Dictionary row. Keep the same selection on later scans. A custom exporter can send `source_id`, `service` and `direction` if independently available. The default template finds Messages across services and directions. A strict SMS-only or incoming-only filter needs device evidence for those properties.

## Wire format

The Shortcut retrieves `GET /v1/messages/window` and converts its two RFC 3339 bounds to Date variables. It checks Body inside Repeat Each. Items with text produce JSON dictionaries. The Otherwise branch emits Nothing. Count Items and Combine Text both consume Repeat Results. Combine Text joins the results with newlines. Get Contents of URL sends JSON with **three text fields**. This keeps quotes, backslashes, emoji and embedded line breaks inside JSON strings. The server accepts adjacent or pretty-printed objects and validates the original item count. Do not interpolate a raw message into a hand-written JSON literal.

```json
{
  "window": "REPLACE_WITH_THE_GET_RESPONSE_WINDOW",
  "count": "1",
  "records": "{\"date\":\"2026-01-01T12:00:01.125+08:00\",\"body\":\"Synthetic\\nsecond line\",\"sender\":\"Example sender\",\"conversation_id\":\"synthetic-thread\"}"
}
```

The template emits a zero count when every match has an empty body. Zero results normally use `count` equal to `"0"` and `records` equal to an empty string. The server also accepts a signed window with an explicit zero count when the empty Combined Text field is omitted. Test this path before scheduling. After checking the serialized count, the server skips legacy attachment-only entries without source IDs if their dates are in the signed window. A backfill can retain a textless item with a stable source ID. The server also accepts the native [array example](example.json) for authenticated history imports. A count mismatch, missing or out-of-window date, malformed object or oversized upload leaves the checkpoint unchanged. After a locked or partial search, a smaller result may still be valid JSON. The service can only check what the phone supplies. The overlap cannot recover messages absent from the phone for longer than the overlap.

## Device checklist

The repository tests verify the action graph, date predicate, placeholder questions, JSON field names and links. The CLI can verify file syntax and sharing signatures on macOS. Device behavior remains an explicit acceptance step.

- On a dedicated test iPhone, try a synthetic SMS and an iMessage. Inspect **Repeat Item** properties in Shortcuts, particularly author, date, conversation identifier, service and direction. Verify an unsaved sender, a sent message, an attachment-only item, a group and a message containing quotes or multiple lines.
- Compare the received count with the number of text dictionaries actually emitted. Check that the stored instant survives a time-zone change. In particular confirm that the format uses the repeat item's Date, including milliseconds and a UTC offset.
- Put one attachment without a caption between two synthetic texts. Expect two JSON dictionaries with a count of two. Check a range with only attachments, a count of zero and a subsequent window that advances.
- Exercise an empty range, a repeated range and a missed run. Confirm overlapping records keep the same ID. A failed upload must preserve the prior watermark. Recheck after a locked run and after reboot before trusting the schedule.
- Check that no callbacks fire for the initial baseline. Subscribe, then receive a new synthetic message and run again. Verify the signed callback by ID. If the phone cannot supply conversation IDs or direction, keep the missing values explicit.

For CI, run `python3 -B -m unittest discover -s scripts -p 'test_*.py'`. Never include a configured shortcut, logs with real data or an exported phone backup in an issue or pull request.
