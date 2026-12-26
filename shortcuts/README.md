# Import iPhone messages

The phone checks each message locally. Only eligible notifications reach the ingest request. These can contain authentication codes. Disable older automations before switching templates. Existing stored history and other API clients are independent of this filter.

## Install

1. Download the signed, credential-free [`Messages.shortcut`](Messages.shortcut) file from this repository and open it on the iPhone. Answer the first two import questions with your HTTPS origin without a trailing slash and the dedicated **ingest** API key without `Bearer`. The published file contains only an invalid placeholder destination and placeholder key. For the third question leave `OFF` or enter one approved number per line in the third Text action. Never commit or share a configured copy.
2. If iOS blocks a downloaded shortcut, build and sign the same template on macOS. The service has no runtime dependency on the signing Mac.

   ```sh
   python3 shortcuts/build.py Messages.unsigned.shortcut
   plutil -lint Messages.unsigned.shortcut
   shortcuts sign --mode anyone --input Messages.unsigned.shortcut --output Messages.local.shortcut
   ```

3. Review the first four Text actions before running. Use a trusted HTTPS endpoint with no redirects. Open the installed Shortcut while unlocked and review the Messages, sharing and network permissions.
3. Open the editor and confirm that **Find Messages** belongs to Messages. Check that **Date is between** the two Date actions, the result limit is off, and Repeat Each uses the Messages output. Check the rules below. A missing action, unresolved parameter or unexpected field is a reason to stop and repair the template first.
4. Run once while unlocked. Review Messages, sharing and network permissions on the phone. Check the server response by temporarily removing the last Nothing action or inspecting the counts through MCP. Verify a second overlapping run adds zero duplicates. A locked phone, a first-run privacy prompt, a network interruption, a device restart or an OS update can delay or prevent a run.

## Schedule on the phone

Apple's documented [Time of Day trigger](https://support.apple.com/guide/shortcuts/apd932ff833f/ios) repeats daily, weekly or monthly. For a target of every 30 minutes, create **48 daily personal automations**. Use 00:00 and 00:30 through 23:00 and 23:30. All 48 refer to the same Shortcut.

- On iOS 26 open Shortcuts → Automation → + → Time of Day. Set the clock time, choose Daily and Run Immediately. Choose the installed Messages shortcut and save. On a newer editor use the Time of Day trigger and run the same shortcut.
- Test two slots first. Verify the next window starts at the greatest stored valid message timestamp. An empty search should leave that lower bound unchanged.
- For a delayed run, run the same Shortcut manually. A dated checkpoint retains the whole gap to the server time. The server polls its outbox only. It cannot wake the phone. Avoid a 1,800-second Wait loop. The [Messages trigger](https://support.apple.com/guide/shortcuts/apdd711f9dff/ios) documents sender and text conditions. The schedule does not depend on a catch-all sender rule.

## On-device rules

The phone checks the direct conversation and number before reading Body. All text from eligible sources qualifies, including untagged messages and one-time codes. A blank body also passes the sender filter.

- Five ASCII digits or a numeric string beginning with `106` qualify automatically.
- For other 3–6 digit codes and national landlines (10–12 digits starting with zero and a nonzero area digit), enter exact numbers in the third Text action. Use one number per line without blank lines, labels, commas or wildcards. Replace `OFF` completely. A synthetic `+86 (12) 0000 0000` becomes `01200000000`. Use domestic digits for the most reliable entry. The list stays on the phone. A match sends the canonical number as part of the conversation URL.
- Require a numeric direct `sms://open?groupid=…`, an empty conversation name and at most one recipient. A `chat…` group ID, a regular mobile number or conflicting metadata blocks export even when listed. Any supplied display name, Author → Person → Phone Numbers and conversation GUID must agree with the canonical number. Repeated identical phones are accepted. The only accepted nonempty GUID is `SMS;-;` plus that number. Service must be empty or SMS (including 短信).
- With one recipient, require at least one matching display number, author number or direct SMS GUID. With zero visible recipients require the matching direct SMS GUID or both a matching display number and explicit SMS service. An absent author alone is never proof. Missing author, recipients and service together can therefore skip legitimate codes when the GUID is unavailable.
- These checks cannot authenticate a sender. Messages may omit author numbers, show a saved contact name, localize fields or encode URLs differently. These cases can skip legitimate notifications. A missing service alone does not establish transport. The workflow uses the projected author locally and performs no contact search.

## What can the action actually export?

Apple [introduced Find Message and Find Conversation](https://support.apple.com/en-us/125148) in the iOS 26 Shortcuts release. The template targets iOS 26+. Apple's release notes confirm action availability. The date predicate, app entity identifiers and property references were cross-checked with an [exporter that reports device testing](https://github.com/Alex-Wengg/relay-imessage/blob/main/Shortcut/build_shortcut.py). Its [limitations](https://github.com/Alex-Wengg/relay-imessage#known-limitations) include incomplete sender and conversation metadata. A signed workflow and a passing payload test do not establish field availability on every iOS release.

The template uses Message body, date, author, service and conversation projections. It checks conversation recipients, display name, name, GUID and URL locally. The record carries body, date, canonical direct thread URL and optional UUID-shaped message GUID or message URL. For overlap with older templates, it also retains an observed SMS service, a direct SMS conversation GUID matching that exact handle, and a sender only when the rendered author and author phone both equal that same approved numeric handle. These repeat only the verified thread number. Author labels and other numbers stay local. It omits contact cards, participant lists, previews, referenced messages, files and reactions. Missing IDs stay empty. A message GUID identifies one message only.

### Textless messages

An approved direct thread still needs enough evidence to distinguish a blank notification from its neighbors. A valid message GUID or projected message URL takes precedence. With neither, the phone requires a date and a single nonzero UUID-shaped Message → transferGUID (optionally prefixed with `at_<index>_`, with one to four decimal index digits). The local Generate Hash action computes SHA-256 over the UTF-8 text `messages-transfer-v1:` followed by that exact token. Only a 64-digit hex result can enter the `properties.attachments` JSON object stream as `{"sha256":"…"}`. The server already includes that decoded list in its fallback ID. No attachment data, filename, URL, size or raw transfer identifier participates in the export.

This is an identifier digest, not a content hash. The installed Messages entity declares the projection, but iOS may omit it. Distinct transfer IDs distinguish otherwise identical observations. Reused identifiers cannot distinguish them, and changing identifiers or legacy projections can still produce duplicates. Missing, malformed or ambiguous identifiers and missing dates in this fallback path increment **Textless without stable ID** locally and skip the row before pagination. The same applies to an unusable hash result. A scan with only skipped rows sends a zero receipt. The counter is visible with local diagnostics enabled.

When the source GUID is absent the server uses a hash of the projected fields. A prior contact label, a differently formatted address or unavailable identity cannot safely be reconstructed. An overlap can therefore still create a duplicate and trigger a callback when an old fallback differs. No server migration is included.

## Search intervals and completion

An imported iPhone workflow showed zero days in Adjust Date. The resulting search had identical endpoints. A fixed lower date returned messages on the same phone. The generator now subtracts seven days using Gregorian calendar fields and carries seconds, minutes, hours and days when constructing the next interval. It preserves the numeric UTC offset of the input and verifies elapsed time before trusting the result. A timezone change that invalidates the planned width stops the scan without an upload.

The offline calendar query returned ten results at its configured limit on iPhone. The sync workflow adds range subdivision, filtering and upload. Its macOS synthetic checks replace Messages and network actions. Device verification of the full workflow is pending.

Bootstrap plans the seven days plus any rounding tail independently of native elapsed time. A mismatch stops before Find. Before any upload, the final interval must match the remaining width, fit the step limit and, on bootstrap, bring the number of uncapped intervals to at least seven. Searches counts returned Find actions. Span reports the requested lookback. Completion uses the remaining width of the Find interval in integer microseconds. An uncapped query advances the cursor even if it returns nothing. Before a nonfinal query the workflow verifies that the native date advanced by the requested step. Search saturation only changes the retry level. The scan no longer uses a duration comparison or a mutable last-page flag to decide when to upload. A seven-day empty bootstrap needs seven daily searches with whole-second bounds, or eight including a fractional tail. If the date does not advance, the diagnostic includes completed intervals and milliseconds advanced, and nothing is sent.

When a dense range ends at a half-second midpoint, the next query completes that second before returning to calendar arithmetic. A saturated minimum step still stops the scan.

The first search covers at most 24 hours. With fewer than 500 results the phone filters locally and advances to the next day or the original upper bound. A result of 500 or more is discarded before filtering, even when the Find Messages limit switch is off. Retry the same lower bound with an hour, a minute, one second and finally a subsecond interval. Only the dense midpoint uses Adjust Date. It adds a computed whole-second offset to a fixed half-second Date because parsing dynamic ISO text can discard fractional seconds. If the device drops the fractional anchor or the interval cannot advance, the scan stops.

Find Messages receives native Date variables. At a shared boundary, the earlier query excludes the upper instant and the next query includes it. The final interval is inclusive. Both ownership and progress use native Date values projected to integer microseconds. Whole-second elapsed time is limited to display and the dense half-second helper.

Only the final complete interval can reach a POST. The repeat exits immediately after the upload path. A missing message date, reversed range, stationary cursor, saturated minimum interval or exhausted 512-search budget stops without even a zero receipt. A visible failure shows a fixed stage, attempts, span in seconds, step limit in milliseconds, last result size and local counts. A failure raised directly by an iOS action may stop execution before this display. Smaller silent caps, source omissions and date predicate behavior require device checks.

### Whole-second upgrade overlap

The template marks its time precision with `properties.datePrecision` set to `microseconds`, including at exact seconds. On a signed incremental scan starting at a whole second, the service compares eligible fallback IDs at that boundary with the previous exporter’s whole-second hash. It preserves the original public ID, timestamp and delivery history. One legacy row can claim only one precise digest. If several otherwise identical observations share a second, the exact match takes precedence within the page. Otherwise the first matching observation claims the old row in scan order. An old export cannot establish which indistinguishable occurrence was originally observed. Further distinct fractional times remain separate. A stable source ID always takes precedence. Signed boundaries are checked before any alias lookup.

## Wire format

The Shortcut reads the inclusive dates from `GET /v1/messages/window`. The Date actions consume whole UTC seconds because the system parser can lose the zone on fractional input. The phone preserves the decimal suffix separately. It rounds the search lower bound down and the upper bound up for Find Messages only. After the unchanged direct-thread and number checks it compares the native message time in integer microseconds with the inclusive signed bounds before projecting Body. The timestamp sent uses those same microseconds. Rows earlier or later by one microsecond are excluded before counting or staging. The signed token stays unchanged.

An empty timeline returns the epoch sentinel. A direct Text equality check selects bootstrap, with a fixed 604,800-second lookback from the server's end. This path never runs the incremental reversed-window check. Any other checkpoint retains the full gap, including its fractional part. Equal bounds are valid. A genuinely reversed range aborts the scan. A stored row exactly at the epoch is indistinguishable from this sentinel. The zero receipt leaves the cursor unchanged.

```json
{
  "window": "REPLACE_WITH_THE_GET_RESPONSE_WINDOW",
  "count": "1", "end": "1", "total": "1",
  "records": "{\"date\":\"2026-01-01T12:00:01Z\",\"body\":\"【Fixture】Test\",\"properties\":{\"conversationURL\":\"sms://open?groupid=78901\",\"GUID\":\"\",\"messageURL\":\"\"}}"
}
```

Each page declares its item count, cumulative one-based `end` and overall `total` as decimal text. A numeric count is also accepted. The decoder checks the number of JSON objects, including pretty-printed dictionaries and entries later ignored. Empty scans send a signed zero count and empty or omitted records. Older one-shot clients can omit both paging fields. The native [array example](example.json) is available for history uploads.

A separate cursor counts selected rows across page resets. The workflow strips grouping separators, requires ASCII decimal text before sending. Unexpected non-ASCII digits stop the upload before a malformed request. For ten selected records the cumulative positions are 4, 8 and 10. The first two responses must confirm pending status, zero inserts and four parsed rows each. The final receipt must omit pending and report ten parsed rows across the entire scan. A failed or missing confirmation blocks later POSTs, including the tail. Network actions may also terminate iOS execution before a response becomes available.

A pending receipt means the server staged the page in PostgreSQL. Only an ordered final page with `end == total` commits the scan and any event jobs. Retry identical bytes or restart with a fresh window after an interruption. Staged content is private and eligible for cleanup on subsequent paged imports after 24 hours. Keep the search unlimited. Paging bounds HTTP payloads, but iOS still has to find and iterate the full range. If the phone silently excludes results before Count, the server cannot detect them.

## Local counts

For a manual run set the fourth Text action to `ON`. After the last attempted request, Show Result displays interval-owned results (Retrieved), Find Messages calls (Searches), elapsed window seconds, last step limit in milliseconds, last result size, the count of group threads, unsupported number formats, multiple recipients, eligible number formats outside the allowlist, missing or conflicting metadata, and accepted rows. Each row counts once at its first failed gate. Unrecognized thread URLs count as ambiguous. These counts describe the current date window before server deduplication. They cannot recover a previous run or count rows iOS omitted. Last page displays only count, end, total and receipt state. Empty receipts omit end and total on the wire. On a rejection, restart with a fresh window. Only the normal filtered payload and paging fields go to the server. The report contains no identifiers or bodies. Restore `OFF` before unattended runs to avoid a modal prompt.

## Synthetic validation

The macOS check used an in-memory system WorkflowKit controller. It substituted fixed search projections, Match Text outcomes and URL transport. The generated date actions, conditions, loops and dictionaries ran on the Mac. A loopback fixture supplied the synthetic GET window and checked the generated POST dictionaries. Empty bootstrap covered seven days, a dense case narrowed four capped searches before paging 18 synthetic rows as 4/4/4/4/2, and a fifth capped result stopped without a POST. These checks do not validate Messages queries, iOS permission prompts, the Match Text intent or the network action on iPhone.

A second Mac fixture exercised a fractional checkpoint and cutoff on the generated native arithmetic and request projection. The two adjacent instants outside the window produced zero rows while the endpoints and two inside neighbors retained their six fractional digits. Messages and transport were substituted, and the inaccessible Match Text intent used equivalent synthetic projections. A Mac fixture cannot confirm how an iPhone resolves the date field or whether the OS supplies the same precision.

A macOS fault-injection run forced the scan's whole-second comparisons to zero, leaving bootstrap subtraction intact. The preceding graph exhausted 512 searches without a POST. With the same fault the checked cursor covered seven distinct daily intervals, then produced a single zero receipt. A separate stale-cursor fixture stopped after one completed interval before querying that day again. This is one reproduction of the counters, not a diagnosis of the original device.

## Device checklist

On a dedicated synthetic test device and endpoint, inspect the imported Match Text, Replace Text and Count actions. Verify that a plain five-digit notification and a listed landline match, while an unlisted landline, ordinary mobile, group, and conflicting author are excluded. Check a missing author with matching direct display and one recipient, then remove the display as well and confirm an ambiguous result without a direct GUID. Confirm an empty store searches the last seven days and that an older nonempty checkpoint still covers its entire gap. On the synthetic device verify Generate Hash uses SHA256 and repeat a pair of textless notifications with distinct transfer IDs at the same timestamp. Verify different digests on the first run, stable digests on replay and a local skip for missing identity. Verify a zero receipt, then five eligible rows interleaved with excluded rows yield pages of four and one. Inspect the permitted fields and retry behavior. Check exact day boundaries, a blank search and a capped search on a synthetic device. Verify the monotonic window cursor and the lack of outgoing pages for incomplete intervals. Repository graph tests simulate projections and network actions. A local macOS WorkflowKit fixture also exercised date arithmetic, branching, repeat termination and POST dictionaries with synthetic search results. The Mac fixture substituted Messages, Match Text and URL transport. It did not access the phone or a real timeline. Apple signing permits sharing and does not exercise Find Messages or prove device behavior.

### Final receipt counters

Local diagnostics show **Accepted** for the number selected on the phone and **Inserted** for the number newly stored across all pages. A retry returns the original counters. **Batch ID** appears when the server supplies a numeric batch identifier. Earlier servers still work. The workflow only extracts these numbers from a validated final receipt.
