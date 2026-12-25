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


# ICU Match Text runs on the phone. A label in a quote or on line two is insufficient.
TAG = r"^【(?![^\S\r\n]*】)[^】\r\n]+】"
STANDARD = r"(?:[0-9]{5}|106[0-9]*)"
SHORT = r"[0-9]{3,6}"
LANDLINE = r"0[1-9][0-9]{8,10}"
HANDLE = "(?:" + STANDARD + "|" + SHORT + "|" + LANDLINE + ")"
OPEN_THREAD = r"\Asms://open\?groupid="
DIRECT = OPEN_THREAD + HANDLE + r"\z"
# A phone may display the same author number twice. A second distinct
# number, a missing author, a named group or conflicting service fails closed.
EVIDENCE = (OPEN_THREAD + "(" + HANDLE + r")\n\1\n\n(?:SMS;-;\1)?\n"
            r"(?i:sms|短信)?\n\1(?:\r?\n\1)*\z")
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
        "Configure the next three Text actions privately: HTTPS origin, ingest key and optional "
        "allowlist (OFF or one exact number per line). Only tagged notifications from verified direct "
        "threads qualify. Five-digit and 106-prefix codes are included automatically. "
        "Eligible text may contain security codes. Check the destination and test with synthetic data first."))
    host = action("gettext", WFTextActionText=text(BASE))
    secret = action("gettext", WFTextActionText=text(KEY))
    numbers = action("gettext", WFTextActionText=text("OFF"))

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
    date_filter = {"Property": "date", "Operator": 1003, "Removable": True,
                   "Values": {"Date": attachment(output(start, "Date")),
                              "AnotherDate": attachment(output(end, "Date"))}}
    found = add("com.apple.MobileSMS.MessageEntity",
                AppIntentDescriptor={"BundleIdentifier": "com.apple.MobileSMS", "TeamIdentifier": "0000000000",
                                     "Name": "Messages", "AppIntentIdentifier": "MessageEntity",
                                     "ActionRequiresAppInstallation": True},
                WFContentItemFilter={"WFSerializationType": "WFContentPredicateTableTemplate", "Value": {
                    "WFActionParameterFilterPrefix": 1, "WFContentPredicateBoundedDate": False,
                    "WFActionParameterFilterTemplates": [date_filter]}},
                WFContentItemLimitEnabled=False, WFContentItemSortProperty="date",
                WFContentItemSortOrder="Oldest First")

    def reset(name):
        empty = action("nothing")
        action("setvariable", WFVariableName=name, WFInput=attachment(output(empty, "Nothing")))

    # Explicit variables avoid implicit Repeat Results carrying rejected entities.
    reset("Selected")
    selected = {"Type": "Variable", "VariableName": "Selected"}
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

    # Project Body first. Only the original, untrimmed message text is tested.
    body = action("gettext", WFTextActionText=text(plain("body")))
    tag = matches(text(output(body, "Text")), TAG)
    tagged = require_one("prefix", tag)

    # A chat... URL fails before looking at any participant or author.
    thread = action("gettext", WFTextActionText=text(output(
        loop, "Repeat Item", field("conversation"), coerce("WFURLContentItem"), string)))
    valid_url = require_one("thread-url", matches(text(output(thread, "Text")), OPEN_THREAD + r"[+()0-9 -]+\z"))
    direct_url = action("text.replace", WFInput=text(output(thread, "Text")), WFReplaceTextFind=OPEN_THREAD,
                        WFReplaceTextReplace="", WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
    number = normalize(text(output(direct_url, "Updated Text")))
    canonical = text("sms://open?groupid=", number)
    normalized = action("gettext", WFTextActionText=canonical)
    address_ok = require_one("direct-service", matches(text(output(normalized, "Text")), DIRECT))
    single = require_one("one-recipient", item("conversation", "recipients"))

    # The phone can render one number twice. Only identical repetitions pass.
    # Never search Contacts or derive identity from text supplied in the body.
    phones = output(loop, "Repeat Item", field("author"), field("person"),
                    coerce("WFContactContentItem"),
                    {"Type": "WFPropertyVariableAggrandizement", "PropertyName": "Phone Numbers"}, string)
    display = normalize(text(plain("conversation", "displayName")))
    proof = text(output(normalized, "Text"), "\n", display, "\n",
                 plain("conversation", "conversationName"), "\n", plain("conversation", "conversationGUID"),
                 "\n", plain("service"), "\n", normalize(text(phones)))
    verified = require_one("confirmed-handle", matches(proof, EVIDENCE))
    allowed = require_one("authorized", matches(text(output(normalized, "Text"), "\n", listed), ALLOWED))

    # Only these two restricted ID projections and the validated direct thread
    # may reach the optional server metadata. Do not serialize a Message entity.
    message_date = output(loop, "Repeat Item", field("date"), {
        "Type": "WFDateFormatVariableAggrandizement",
        "WFDateFormatStyle": "ISO 8601", "WFISO8601IncludeTime": True,
    })

    guid = matches(text(plain("GUID")), r"\A" + UUID + r"\z")
    message_url = matches(text(output(loop, "Repeat Item", coerce("WFURLContentItem"), string)),
                          r"\Asms://open\?message-guid=" + UUID + r"\z")
    record = action("dictionary", WFItems=dictionary({
        "date": text(message_date),
        "body": text(output(body, "Text")),
        "properties": dictionary({
            "conversationURL": text(output(normalized, "Text")),
            "GUID": text(guid),
            "messageURL": text(message_url),
        }),
    }))
    serialized = action("gettext", WFTextActionText=text(output(record, "Dictionary")))
    action("appendvariable", WFVariableName="Selected", WFInput=attachment(output(serialized, "Text")))
    for gate in (allowed, verified, single, address_ok, valid_url, tagged):
        close(gate)
    action("nothing")
    action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=2)

    # Count only the allowed dictionaries, then page this exact list in order.
    total = action("count", Input=attachment(selected), WFCountType="Items")
    nonempty = condition("nonempty", output(total, "Count"), 2, WFNumberValue=0)
    reset("Page")
    pages = str(uuid.uuid5(NAMESPACE, "notification-pages")).upper()
    accepted = action("repeat.each", GroupingIdentifier=pages, WFControlFlowMode=0,
                      WFInput=attachment(selected))
    action("appendvariable", WFVariableName="Page", WFInput=attachment(output(accepted, "Repeat Item")))
    page = {"Type": "Variable", "VariableName": "Page"}
    size = action("count", Input=attachment(page), WFCountType="Items")

    def send_page(count, position):
        lines = action("text.combine", text=attachment(page), WFTextSeparator="New Lines")
        action("downloadurl", WFURL=address("ingest"), WFHTTPMethod="POST", WFHTTPHeaders=headers,
               WFHTTPBodyType="JSON", WFJSONValues=dictionary({
                   "window": text(read_window("window")), "count": text(output(count, "Count")),
                   "records": text(output(lines, "Combined Text")),
                   "end": text(position), "total": text(output(total, "Count")),
               }))

    # Bound the doubly escaped JSON even for large text fields. A missed page
    # causes the next cumulative position check to fail on the server.
    full = condition("full", output(size, "Count"), 4, WFNumberValue=4)
    send_page(size, output(accepted, "Repeat Index"))
    reset("Page")
    close(full)
    action("nothing")
    action("repeat.each", GroupingIdentifier=pages, WFControlFlowMode=2)
    remaining = action("count", Input=attachment(page), WFCountType="Items")
    tail = condition("tail", output(remaining, "Count"), 2, WFNumberValue=0)
    send_page(remaining, output(total, "Count"))
    close(tail)
    close(nonempty)
    zero = condition("empty", output(total, "Count"), 4, WFNumberValue=0)
    action("downloadurl", WFURL=address("ingest"), WFHTTPMethod="POST", WFHTTPHeaders=headers,
           WFHTTPBodyType="JSON", WFJSONValues=dictionary({
               "window": text(read_window("window")), "count": text("0"), "records": text(""),
           }))
    close(zero)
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
        ],
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    args.output.write_bytes(plistlib.dumps(build(), fmt=plistlib.FMT_BINARY, sort_keys=True))
