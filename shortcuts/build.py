#!/usr/bin/env python3
"""Produce a credential-free Shortcuts workflow for local signing on macOS."""
import argparse
from pathlib import Path
import plistlib
import uuid

NAMESPACE = uuid.UUID("f8b30ee4-3714-46ff-96f5-194e59190727")
BASE = "https://ingest.example.invalid"
KEY = "REPLACE_WITH_INGEST_KEY"


def output(action, name, *properties):
    ref = {"Type": "ActionOutput", "OutputUUID": action, "OutputName": name}
    if properties:
        ref["Aggrandizements"] = list(properties)
    return ref


def field(name):
    return {"Type": "WFPropertyVariableAggrandizement", "PropertyName": name,
            "PropertyUserInfo": {"WFLinkEntityContentPropertyUserInfoPropertyIdentifier": name}}


def attachment(ref):
    return {"WFSerializationType": "WFTextTokenAttachment", "Value": ref}


def text(*parts):
    value = ""
    variables = {}
    for part in parts:
        if isinstance(part, str):
            value += part
        else:
            pos = len(value.encode("utf-16-le")) // 2
            variables[f"{{{pos}, 1}}"] = part
            value += "\ufffc"
    data = {"string": value}
    if variables:
        data["attachmentsByRange"] = variables
    return {"WFSerializationType": "WFTextTokenString", "Value": data}


def dictionary(items):
    fields = [{"WFItemType": 1 if v["WFSerializationType"] == "WFDictionaryFieldValue" else 0, "WFKey": text(k), "WFValue": v} for k, v in items.items()]
    return {"WFSerializationType": "WFDictionaryFieldValue", "Value": {"WFDictionaryFieldValueItems": fields}}


STANDARD = r"(?:[0-9]{5}|106[0-9]*)"
SHORT = r"[0-9]{3,6}"
LANDLINE = r"0[1-9][0-9]{8,10}"
HANDLE = "(?:" + STANDARD + "|" + SHORT + "|" + LANDLINE + ")"
OPEN_THREAD = r"\Asms://open\?groupid="
DIRECT = OPEN_THREAD + HANDLE + r"\z"
# Proof lines: canonical URL, recipient count, display, name, GUID, service,
# author phones. Every present identity must agree. Without a recipient count,
# insist on a direct SMS GUID or explicit SMS service plus a matching display.
SMS = r"(?i:sms|短信)"
EVIDENCE = (OPEN_THREAD + "(" + HANDLE + r")\n"
            r"(?:1\n(?=\1\n|\n\nSMS;-;\1\n|\n\n\n[^\n]*\n\1)"
            r"|0\n(?=\1?\n\nSMS;-;\1\n|\1\n\n\n" + SMS + r"\n))"
            r"\1?\n\n(?:SMS;-;\1)?\n" + SMS + r"?\n(?:\1(?:\r?\n\1)*)?\z")
# Compare literal lines. Even a permissive list cannot expand HANDLE.
ALLOWED = (OPEN_THREAD + "(?:" + STANDARD + r"\n[\s\S]*|(" + HANDLE +
           r")\n(?:[0-9]+\r?\n)*\1(?:\r?\n[0-9]+)*)\z")
UUID = r"[0-9A-Fa-f]{8}-(?:[0-9A-Fa-f]{4}-){3}[0-9A-Fa-f]{12}"


def build():
    actions = []

    def add(name, **params):
        uid = str(uuid.uuid5(NAMESPACE, f"{name}/{len(actions)}")).upper()
        actions.append({"WFWorkflowActionIdentifier": name, "WFWorkflowActionParameters": dict(params, UUID=uid)})
        return uid

    def action(name, **params):
        return add("is.workflow.actions." + name, **params)

    action("comment", WFCommentActionText=(
        "Configure the next four Text actions privately: HTTPS origin, ingest key and optional "
        "allowlist (OFF or one exact number per line) and local diagnostics (ON for manual runs). Only messages from verified direct "
        "threads qualify. Five-digit and 106-prefix codes are included automatically. "
        "Eligible text may contain security codes. Check the destination and test with synthetic data first."))
    host = action("gettext", WFTextActionText=text(BASE))
    secret = action("gettext", WFTextActionText=text(KEY))
    numbers = action("gettext", WFTextActionText=text("OFF"))

    diagnostics = action("gettext", WFTextActionText=text("OFF"))

    def normalize(value):
        # Only normalize a complete mainland landline. Preserve line boundaries.
        pattern = (r"(?m)^(?:\+86[ -]?(?:\(([1-9][0-9]{1,2})\)|([1-9][0-9]{1,2}))"
                   r"|0([1-9][0-9]{1,2}))[ -]?([0-9]{3,4})[ -]?([0-9]{4})$")
        step = action("text.replace", WFInput=value, WFReplaceTextFind=pattern,
                      WFReplaceTextReplace="0$1$2$3$4$5", WFReplaceTextRegularExpression=True,
                      WFReplaceTextCaseSensitive=True)
        return output(step, "Updated Text")

    listed = normalize(text(output(numbers, "Text")))
    headers = dictionary({"Authorization": text("Bearer ", output(secret, "Text"))})

    def address(endpoint):
        return text(output(host, "Text"), "/v1/messages/", endpoint)

    fetch = action("downloadurl", WFURL=address("window"), WFHTTPMethod="GET", WFHTTPHeaders=headers)
    bounds = action("detect.dictionary", WFInput=attachment(output(fetch, "Contents of URL")))

    def read_window(key):
        return output(bounds, "Dictionary", {"Type": "WFDictionaryValueVariableAggrandizement", "DictionaryKey": key})

    start, end = [action("date", WFDateActionMode="Specified Date", WFDateActionDate=text(read_window(k)))
                  for k in ("from", "until")]
    def reset(name):
        empty = action("nothing")
        action("setvariable", WFVariableName=name, WFInput=attachment(output(empty, "Nothing")))

    def condition(label, ref, comparison, **params):
        uid = str(uuid.uuid5(NAMESPACE, label)).upper()
        action("conditional", GroupingIdentifier=uid, WFControlFlowMode=0, WFCondition=comparison,
               WFInput={"Type": "Variable", "Variable": attachment(ref)}, **params)
        return uid

    def close(uid):
        return action("conditional", GroupingIdentifier=uid, WFControlFlowMode=2)

    def matches(value, pattern):
        match = action("text.match", text=value, WFMatchTextPattern=pattern, WFMatchTextCaseSensitive=True)
        return output(match, "Matches")

    def require_one(label, ref):
        size = action("count", Input=attachment(ref), WFCountType="Items")
        return condition(label, output(size, "Count"), 4, WFNumberValue=1)

    def reject_else(gate, bucket):
        action("conditional", GroupingIdentifier=gate, WFControlFlowMode=1)
        marker = action("gettext", WFTextActionText=text("1"))
        action("appendvariable", WFVariableName=bucket, WFInput=attachment(output(marker, "Text")))
        close(gate)

    def variable(name):
        return {"Type": "Variable", "VariableName": name}

    def assign(name, ref):
        action("setvariable", WFVariableName=name, WFInput=attachment(ref))

    def count_items(ref):
        return output(action("count", Input=attachment(ref), WFCountType="Items"), "Count")

    # Snapshot counters as wire strings before URL actions. Shortcuts can
    # render grouping separators when interpolating Count into a Text token.
    def decimal(ref):
        # Only transform Count outputs, never timestamps, records or the window.
        # Transliterate decimal digit sets before stripping numeric separators.
        value = text(ref)
        for digit in range(10):
            glyphs = "".join(chr(zero + digit) for zero in (0x660, 0x6F0, 0x966, 0x9E6, 0xE50, 0xFF10))
            step = action("text.replace", WFInput=value, WFReplaceTextFind="[" + glyphs + "]",
                          WFReplaceTextReplace=str(digit), WFReplaceTextRegularExpression=True,
                          WFReplaceTextCaseSensitive=True)
            value = text(output(step, "Updated Text"))
        clean = action("text.replace", WFInput=value,
                       WFReplaceTextFind=r"(?<=[0-9])[,.'’\u066c\s\u2009\u202f](?=[0-9]{2,3}(?:[^0-9]|$))",
                       WFReplaceTextReplace="", WFReplaceTextRegularExpression=True,
                       WFReplaceTextCaseSensitive=True)
        return output(clean, "Updated Text")

    def iso(ref):
        return dict(ref, Aggrandizements=ref.get("Aggrandizements", []) + [{
            "Type": "WFDateFormatVariableAggrandizement",
            "WFDateFormatStyle": "ISO 8601", "WFISO8601IncludeTime": True,
        }])

    def split_date(ref):
        # Use the same precision for split validation and boundary ownership.
        # The exported message date remains the original ISO projection.
        return dict(ref, Aggrandizements=ref.get("Aggrandizements", []) + [{
            "Type": "WFDateFormatVariableAggrandizement",
            "WFDateFormatStyle": "Custom", "WFDateFormat": "yyyy-MM-dd'T'HH:mm:ss.SSSXXXXX",
            "WFDateFormatLocale": "en_US_POSIX",
        }])

    # Explicit variables avoid implicit Repeat Results carrying rejected entities.
    for bucket in ("Retrieved", "GroupID", "Format", "Multiple", "Unlisted", "Ambiguous", "NoIdentity", "Selected"):
        reset(bucket)
    selected = {"Type": "Variable", "VariableName": "Selected"}
    # Never filter or send a saturated result. Narrow it at a real message
    # timestamp and retry the left interval first, independent of sort direction.
    one = action("gettext", WFTextActionText=text("1"))
    assign("Searching", output(one, "Text"))
    reset("Complete")
    reset("Boundary")
    # Keep the original signed token. Only the epoch sentinel bootstraps
    # from the last week. A real older checkpoint must retain the whole gap.
    epoch = require_one("bootstrap", matches(text(read_window("from")), r"\A1970-01-01T00:00:00Z\z"))
    week = action("adjustdate", WFDate=attachment(output(end, "Date")), WFAdjustDateAction="Subtract",
                  WFDuration={"WFSerializationType": "WFQuantityFieldValue",
                              "Value": {"Unit": "days", "Magnitude": 7}})
    assign("Lower", output(week, "Adjusted Date"))
    action("conditional", GroupingIdentifier=epoch, WFControlFlowMode=1)
    assign("Lower", output(start, "Date"))
    close(epoch)
    assign("Upper", output(end, "Date"))
    scan = str(uuid.uuid5(NAMESPACE, "scan-ranges")).upper()
    scan_loop = action("repeat.count", GroupingIdentifier=scan, WFControlFlowMode=0, WFRepeatCount=512)
    active = condition("active", count_items(variable("Searching")), 4, WFNumberValue=1)
    assign("Searches", output(scan_loop, "Repeat Index"))
    date_filter = {"Property": "date", "Operator": 1003, "Removable": True,
                   "Values": {"Date": attachment(variable("Lower")),
                              "AnotherDate": attachment(variable("Upper"))}}
    found = add("com.apple.MobileSMS.MessageEntity",
                AppIntentDescriptor={"BundleIdentifier": "com.apple.MobileSMS", "TeamIdentifier": "0000000000",
                                     "Name": "Messages", "AppIntentIdentifier": "MessageEntity",
                                     "ActionRequiresAppInstallation": True},
                WFContentItemFilter={"WFSerializationType": "WFContentPredicateTableTemplate", "Value": {
                    "WFActionParameterFilterPrefix": 1, "WFContentPredicateBoundedDate": False,
                    "WFActionParameterFilterTemplates": [date_filter]}},
                WFContentItemLimitEnabled=False, WFContentItemSortProperty="date",
                WFContentItemSortOrder="Oldest First")

    saturated = condition("saturated", count_items(output(found, "Messages")), 2, WFNumberValue=499)
    middle = action("getitemfromlist", WFInput=attachment(output(found, "Messages")),
                    WFItemSpecifier="Item At Index", WFItemIndex=250)
    pivot = split_date(output(middle, "Item from List", field("date")))
    pivot_text = action("gettext", WFTextActionText=text(pivot))
    # 300 rows at each of two consecutive seconds can make the inclusive
    # retry hit the lower edge. Split in the gap instead of dropping ties.
    assign("Pivot", output(pivot_text, "Text"))
    stationary = require_one("dense-start", matches(
        text(output(pivot_text, "Text"), "\n", split_date(variable("Lower"))),
        r"\A([0-9]{4}-[^\n]+)\n\1\z"))
    half = action("text.replace", WFInput=text(output(pivot_text, "Text")),
                  WFReplaceTextFind=r"(?<=:[0-9]{2})\.000(?=Z\z|[+-][0-9]{2}:[0-9]{2}\z)",
                  WFReplaceTextReplace=".500", WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
    assign("Pivot", output(half, "Updated Text"))
    close(stationary)
    earlier = action("date", WFDateActionMode="Specified Date", WFDateActionDate=text(variable("Pivot")))
    edges = text(variable("Pivot"), "\n", split_date(output(earlier, "Date")), "\n",
                 split_date(variable("Lower")), "\n", split_date(variable("Upper")))
    progress = matches(edges, r"\A([0-9]{4}-[^\n]+)\n\1\n(?!\1\n)[^\n]+\n(?!\1\z)[^\n]+\z")
    split = require_one("valid-pivot", progress)
    assign("Upper", output(earlier, "Date"))
    assign("Boundary", variable("Pivot"))
    action("conditional", GroupingIdentifier=split, WFControlFlowMode=1)
    reset("Searching")
    close(split)
    action("conditional", GroupingIdentifier=saturated, WFControlFlowMode=1)

    group = str(uuid.uuid5(NAMESPACE, "messages-loop")).upper()
    loop = action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=0,
                  WFInput=attachment(output(found, "Messages")))

    def item(*names):
        return output(loop, "Repeat Item", *(field(name) for name in names))

    def coerce(kind):
        return {"Type": "WFCoercionVariableAggrandizement", "CoercionItemClass": kind}

    string = coerce("WFStringContentItem")

    def plain(*names):
        return output(loop, "Repeat Item", *(field(name) for name in names), string)

    # The right interval owns the exact split timestamp, including ties.
    # An empty boundary marks the final inclusive interval.
    message_date = iso(item("date"))
    boundary = matches(text(split_date(item("date")), "\n", variable("Boundary")), r"\A([^\n]+)\n\1\z")
    owned = condition("owned", count_items(boundary), 4, WFNumberValue=0)
    action("appendvariable", WFVariableName="Retrieved", WFInput=attachment(output(one, "Text")))
    # A chat... URL fails before looking at any participant or author.
    thread = action("gettext", WFTextActionText=text(output(
        loop, "Repeat Item", field("conversation"), coerce("WFURLContentItem"), string)))
    known = require_one("known-thread", matches(text(output(thread, "Text")), OPEN_THREAD + r"(?:chat[0-9]+|[+()0-9 -]+)\z"))
    valid_url = require_one("thread-url", matches(text(output(thread, "Text")), OPEN_THREAD + r"[+()0-9 -]+\z"))
    direct_url = action("text.replace", WFInput=text(output(thread, "Text")), WFReplaceTextFind=OPEN_THREAD,
                        WFReplaceTextReplace="", WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
    number = normalize(text(output(direct_url, "Updated Text")))
    canonical = text("sms://open?groupid=", number)
    normalized = action("gettext", WFTextActionText=canonical)
    address_ok = require_one("direct-service", matches(text(output(normalized, "Text")), DIRECT))
    recipients = action("count", Input=attachment(item("conversation", "recipients")), WFCountType="Items")
    multiple = condition("multiple", output(recipients, "Count"), 2, WFNumberValue=1)
    marker = action("gettext", WFTextActionText=text("1"))
    action("appendvariable", WFVariableName="Multiple", WFInput=attachment(output(marker, "Text")))
    action("conditional", GroupingIdentifier=multiple, WFControlFlowMode=1)

    # The phone can render one number twice. Only identical repetitions pass.
    # Never search Contacts or derive identity from text supplied in the body.
    phones = output(loop, "Repeat Item", field("author"), field("person"),
                    coerce("WFContactContentItem"),
                    {"Type": "WFPropertyVariableAggrandizement", "PropertyName": "Phone Numbers"}, string)
    display = normalize(text(plain("conversation", "displayName")))
    proof = text(output(normalized, "Text"), "\n", decimal(output(recipients, "Count")), "\n", display, "\n",
                 plain("conversation", "conversationName"), "\n", plain("conversation", "conversationGUID"),
                 "\n", plain("service"), "\n", normalize(text(phones)))
    allowed = require_one("authorized", matches(text(output(normalized, "Text"), "\n", listed), ALLOWED))
    verified = require_one("confirmed-handle", matches(proof, EVIDENCE))

    body = action("gettext", WFTextActionText=text(plain("body")))
    # Preserve only legacy identity projections independently confirmed by the
    # service thread. Never serialize an arbitrary author label or contact.
    service = matches(text(plain("service")), r"\A(?:sms|SMS)\z")
    thread_guid = matches(text(plain("conversation", "conversationGUID"), "\n", number),
                          r"\ASMS;-;([0-9]+)(?=\n\1\z)")
    sender = matches(text(plain("author"), "\n", number, "\n", normalize(text(phones))),
                     r"\A([0-9]+)(?=\n\1\n\1(?:\r?\n\1)*\z)")
    guid = matches(text(plain("GUID")), r"\A" + UUID + r"\z")
    message_url = matches(text(output(loop, "Repeat Item", coerce("WFURLContentItem"), string)),
                          r"\Asms://open\?message-guid=" + UUID + r"\z")
    # The server hashes media projections for dated textless rows without
    # a source ID. A thread and a timestamp alone would merge unrelated files.
    # Reset the projection and overwrite the identity on every eligible row.
    reset("MediaIdentity")
    direct_identity = matches(text(output(body, "Text"), guid, message_url), r"\A[\s\S]+\z")
    assign("Identity", direct_identity)
    fallback = condition("textless-fallback", count_items(direct_identity), 4, WFNumberValue=0)
    transfer = matches(text(plain("transferGUID")),
                       r"\A(?:at_[0-9]{1,4}_)?(?!0{8}-(?:0{4}-){3}0{12}\z)" + UUID + r"\z")
    # Only an entity transfer identifier with a date can reach Generate Hash.
    # Never coerce a file to text, read its contents or hash a filename.
    valid = require_one("dated-transfer", matches(
        text(message_date, "\n", transfer), r"\A[0-9]{4}-[^\n]+T[^\n]+\n[^\n]+\z"))
    material = action("gettext", WFTextActionText=text("messages-transfer-v1:", transfer))
    hashed = action("hash", WFInput=attachment(output(material, "Text")), WFHashType="SHA256")
    digest = matches(text(output(hashed, "Hash")), r"\A[0-9a-fA-F]{64}\z")
    assign("Identity", digest)
    # The existing ingest decoder reads a sequence of JSON objects from text.
    # Only a fixed-width hex match can be interpolated here.
    media = action("gettext", WFTextActionText=text('{"sha256":"', digest, '"}'))
    assign("MediaIdentity", output(media, "Text"))
    close(valid)
    close(fallback)
    identified = require_one("identified", variable("Identity"))
    record = action("dictionary", WFItems=dictionary({
        "date": text(message_date),
        "body": text(output(body, "Text")),
        "sender": text(sender),
        "properties": dictionary({
            "conversationURL": text(output(normalized, "Text")),
            "conversation": dictionary({"conversationGUID": text(thread_guid)}),
            "service": text(service),
            "GUID": text(guid),
            "messageURL": text(message_url),
            "attachments": text(variable("MediaIdentity")),
        }),
    }))
    serialized = action("gettext", WFTextActionText=text(output(record, "Dictionary")))
    action("appendvariable", WFVariableName="Selected", WFInput=attachment(output(serialized, "Text")))
    reject_else(identified, "NoIdentity")
    reject_else(verified, "Ambiguous")
    reject_else(allowed, "Unlisted")
    close(multiple)
    reject_else(address_ok, "Format")
    reject_else(valid_url, "GroupID")
    reject_else(known, "Ambiguous")
    close(owned)
    action("nothing")
    action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=2)

    final = condition("final-range", count_items(variable("Boundary")), 4, WFNumberValue=0)
    assign("Complete", output(one, "Text"))
    reset("Searching")
    action("conditional", GroupingIdentifier=final, WFControlFlowMode=1)
    assign("Lower", variable("Upper"))
    assign("Upper", output(end, "Date"))
    reset("Boundary")
    close(final)
    close(saturated)
    close(active)
    action("nothing")
    action("repeat.count", GroupingIdentifier=scan, WFControlFlowMode=2)

    # A stalled split or exhausted scan must not send even an empty receipt.
    complete = condition("complete", count_items(variable("Complete")), 4, WFNumberValue=1)
    total = action("count", Input=attachment(selected), WFCountType="Items")
    wire_total = decimal(output(total, "Count"))
    zero_text = output(action("gettext", WFTextActionText=text("0")), "Text")
    reset("Progress")
    reset("Page")
    assign("Sending", output(one, "Text"))
    assign("Receipt", output(action("gettext", WFTextActionText=text("unconfirmed")), "Text"))

    def post(label, count, end_position, records, paged=True):
        # All substitutions in this diagnostic come from local counters.
        assign("Wire", output(action("gettext", WFTextActionText=text(
            "count=", count, " end=", end_position, " total=", wire_total)), "Text"))
        valid = require_one(label + "-decimal", matches(
            text(count, "\n", end_position, "\n", wire_total),
            r"\A[0-4]\n(?:0|[1-9][0-9]*)\n(?:0|[1-9][0-9]*)\z"))
        fields = {"window": text(read_window("window")), "count": text(count), "records": records}
        if paged:
            fields.update({"end": text(end_position), "total": text(wire_total)})
        request = action("downloadurl", WFURL=address("ingest"), WFHTTPMethod="POST", WFHTTPHeaders=headers,
                         WFHTTPBodyType="JSON", WFJSONValues=dictionary(fields))
        # Shortcuts may expose an HTTP error as plain text. Accept only a
        # positive receipt and never display the returned content.
        response = output(request, "Contents of URL")
        data = text(count, "\n", end_position, "\n", wire_total, "\n", response)
        # Restrict receipts to numeric counters and the optional staging flag.
        shape = (r'(?=\s*\{\s*(?:"[a-z_]+"\s*:\s*(?:[0-9]+|true)\s*,\s*)*'
                 r'"[a-z_]+"\s*:\s*(?:[0-9]+|true)\s*\}\s*\z)(?![\s\S]*"error"\s*:)')
        staged = (r'\A([1-4])\n([0-9]+)\n(?!\2\n)[0-9]+\n' + shape +
                  r'(?=[\s\S]*"parsed"\s*:\s*\1\s*[,}])(?=[\s\S]*"inserted"\s*:\s*0\s*[,}])'
                  r'[\s\S]*"pending"\s*:\s*(?:true|1)\s*[,}][\s\S]*\z')
        committed = (r'\A[0-4]\n([0-9]+)\n\1\n' + shape + r'(?![\s\S]*"pending"\s*:)'
                     r'(?=[\s\S]*"parsed"\s*:\s*\1\s*[,}])'
                     r'[\s\S]*"inserted"\s*:\s*[0-9]+\s*[,}][\s\S]*\z')
        pending = require_one(label + "-pending", matches(data, staged))
        status = action("gettext", WFTextActionText=text("pending"))
        assign("Receipt", output(status, "Text"))
        action("conditional", GroupingIdentifier=pending, WFControlFlowMode=1)
        saved = require_one(label + "-committed", matches(data, committed))
        status = action("gettext", WFTextActionText=text("committed"))
        assign("Receipt", output(status, "Text"))
        action("conditional", GroupingIdentifier=saved, WFControlFlowMode=1)
        reset("Sending")
        error = matches(text(response), r"\Ainvalid batch: (?:page_bounds|page_sequence)\s*\z")
        status = action("gettext", WFTextActionText=text("rejected or invalid receipt ", error))
        assign("Receipt", output(status, "Text"))
        close(saved)
        close(pending)
        action("conditional", GroupingIdentifier=valid, WFControlFlowMode=1)
        reset("Sending")
        status = action("gettext", WFTextActionText=text("invalid number format"))
        assign("Receipt", output(status, "Text"))
        close(valid)

    # Count one marker per filtered record. This cursor survives page resets
    # and never reads a Repeat Index from the search or dictionary loops.
    nonempty = condition("nonempty", output(total, "Count"), 2, WFNumberValue=0)
    pages = str(uuid.uuid5(NAMESPACE, "notification-pages")).upper()
    accepted = action("repeat.each", GroupingIdentifier=pages, WFControlFlowMode=0,
                      WFInput=attachment(selected))
    sending = require_one("sending", variable("Sending"))
    action("appendvariable", WFVariableName="Progress", WFInput=attachment(output(one, "Text")))
    action("appendvariable", WFVariableName="Page", WFInput=attachment(output(accepted, "Repeat Item")))
    page = variable("Page")
    size = count_items(page)
    full = condition("full", size, 4, WFNumberValue=4)
    lines = action("text.combine", text=attachment(page), WFTextSeparator="New Lines")
    post("full", decimal(size), decimal(count_items(variable("Progress"))), text(output(lines, "Combined Text")))
    reset("Page")
    close(full)
    close(sending)
    action("nothing")
    action("repeat.each", GroupingIdentifier=pages, WFControlFlowMode=2)
    healthy = require_one("healthy", variable("Sending"))
    remaining = count_items(page)
    tail = condition("tail", remaining, 2, WFNumberValue=0)
    lines = action("text.combine", text=attachment(page), WFTextSeparator="New Lines")
    post("tail", decimal(remaining), decimal(count_items(variable("Progress"))), text(output(lines, "Combined Text")))
    close(tail)
    close(healthy)
    close(nonempty)
    zero = condition("empty", output(total, "Count"), 4, WFNumberValue=0)
    post("zero", zero_text, zero_text, text(""), paged=False)
    close(zero)

    # Show only local counters and fixed statuses after the last attempt.
    debug = require_one("diagnostics", matches(text(output(diagnostics, "Text")), r"\AON\z"))

    def bucket_size(bucket):
        return count_items(variable(bucket))

    summary = text("Retrieved: ", bucket_size("Retrieved"),
                   "\nSearches: ", variable("Searches"),
                   "\nChat ID: ", bucket_size("GroupID"),
                   "\nOutside number format: ", bucket_size("Format"),
                   "\nMultiple recipients: ", bucket_size("Multiple"),
                   "\nNot on allowed list: ", bucket_size("Unlisted"),
                   "\nMissing or conflicting metadata: ", bucket_size("Ambiguous"),
                   "\nTextless without stable ID: ", bucket_size("NoIdentity"),
                   "\nAccepted: ", wire_total,
                   "\nLast page: ", variable("Wire"), "\nReceipt: ", variable("Receipt"))
    action("showresult", Text=summary)
    close(debug)
    action("conditional", GroupingIdentifier=complete, WFControlFlowMode=1)
    action("showresult", Text=text("Incomplete search. No records sent. Check the date range and retry."))
    close(complete)
    action("nothing")
    return {
        "WFWorkflowActions": actions,
        "WFWorkflowIcon": {"WFWorkflowIconStartColor": 463140863, "WFWorkflowIconGlyphNumber": 59414},
        "WFWorkflowTypes": [], "WFWorkflowInputContentItemClasses": [], "WFWorkflowOutputContentItemClasses": [],
        "WFWorkflowMinimumClientVersion": 900, "WFWorkflowMinimumClientVersionString": "900",
        "WFWorkflowHasShortcutInputVariables": False, "WFWorkflowHasOutputFallback": False,
        "WFWorkflowImportQuestions": [
            {"ActionIndex": 1, "Category": "Parameter", "ParameterKey": "WFTextActionText",
             "Text": "HTTPS origin without a trailing slash", "DefaultValue": BASE},
            {"ActionIndex": 2, "Category": "Parameter", "ParameterKey": "WFTextActionText",
             "Text": "Ingest API key only (stored as text on this device)", "DefaultValue": KEY},
            {"ActionIndex": 3, "Category": "Parameter", "ParameterKey": "WFTextActionText",
             "Text": "Optional allowlist: OFF or one exact short code or landline per line", "DefaultValue": "OFF"},
            {"ActionIndex": 4, "Category": "Parameter", "ParameterKey": "WFTextActionText",
             "Text": "Local counts: ON for manual checks, OFF for automation", "DefaultValue": "OFF"},
        ],
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    args.output.write_bytes(plistlib.dumps(build(), fmt=plistlib.FMT_BINARY, sort_keys=True))
