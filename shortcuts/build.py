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
    fields = [{"WFItemType": 0, "WFKey": text(k), "WFValue": v} for k, v in items.items()]
    return {"WFSerializationType": "WFDictionaryFieldValue", "Value": {"WFDictionaryFieldValueItems": fields}}


def build():
    actions = []

    def add(name, **params):
        uid = str(uuid.uuid5(NAMESPACE, f"{name}/{len(actions)}")).upper()
        actions.append({"WFWorkflowActionIdentifier": name, "WFWorkflowActionParameters": dict(params, UUID=uid)})
        return uid

    def action(name, **params):
        return add("is.workflow.actions." + name, **params)

    action("comment", WFCommentActionText=(
        "Configure the next two Text actions privately. Use your HTTPS origin without a trailing slash "
        "and the ingest key only. Run manually while unlocked first. This reads Messages and sends "
        "dates, text and available author and conversation fields to that server."))
    host = action("gettext", WFTextActionText=text(BASE))
    secret = action("gettext", WFTextActionText=text(KEY))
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
    group = str(uuid.uuid5(NAMESPACE, "messages-loop")).upper()
    loop = action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=0,
                  WFInput=attachment(output(found, "Messages")))

    def item(*names):
        return output(loop, "Repeat Item", *(field(name) for name in names))

    def as_text(*names):
        ref = item(*names)
        ref["Aggrandizements"].append({"Type": "WFCoercionVariableAggrandizement",
                                       "CoercionItemClass": "WFStringContentItem"})
        return text(ref)

    # Repeat Results is the filtered list. Count and Combine Text consume the same list.
    has_body = str(uuid.uuid5(NAMESPACE, "text-only")).upper()
    body = action("gettext", WFTextActionText=as_text("body"))
    action("conditional", GroupingIdentifier=has_body, WFControlFlowMode=0, WFCondition=100,
           WFInput={"Type": "Variable", "Variable": attachment(output(body, "Text"))})
    date = action("format.date", WFDate=attachment(item("date")), WFDateFormatStyle="Custom",
                  WFDateFormat="yyyy-MM-dd'T'HH:mm:ss.SSSXXXXX", WFDateFormatLocale="en_US_POSIX")
    record = action("dictionary", WFItems=dictionary({
        "date": text(output(date, "Formatted Date")),
        "body": text(output(body, "Text")),
        "sender": as_text("author"),
        "conversation_id": as_text("conversation", "conversationGUID"),
    }))
    action("gettext", WFTextActionText=text(output(record, "Dictionary")))
    action("conditional", GroupingIdentifier=has_body, WFControlFlowMode=1)
    action("nothing")
    action("conditional", GroupingIdentifier=has_body, WFControlFlowMode=2)
    result = action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=2)
    # Nothing in the otherwise branch contributes no Repeat Result. Both actions
    # consume the same serialized dictionaries, including an empty result set.
    count = action("count", Input=attachment(output(result, "Repeat Results")), WFCountType="Items")
    lines = action("text.combine", text=attachment(output(result, "Repeat Results")), WFTextSeparator="New Lines")
    action("downloadurl", WFURL=address("ingest"), WFHTTPMethod="POST", WFHTTPHeaders=headers,
           WFHTTPBodyType="JSON", WFJSONValues=dictionary({
               "window": text(read_window("window")), "count": text(output(count, "Count")),
               "records": text(output(lines, "Combined Text")),
           }))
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
        ],
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    args.output.write_bytes(plistlib.dumps(build(), fmt=plistlib.FMT_BINARY, sort_keys=True))
