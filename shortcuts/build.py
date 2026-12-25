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
        "text, dates, sender and participant contact details, conversation previews, locations, links, reactions, referenced text and attachment metadata to that server."))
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
    total = action("count", Input=attachment(output(found, "Messages")), WFCountType="Items")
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

    def condition(label, ref, comparison, **params):
        uid = str(uuid.uuid5(NAMESPACE, label)).upper()
        action("conditional", GroupingIdentifier=uid, WFControlFlowMode=0, WFCondition=comparison,
               WFInput={"Type": "Variable", "Variable": attachment(ref)}, **params)
        return uid

    def close(uid):
        return action("conditional", GroupingIdentifier=uid, WFControlFlowMode=2)

    # Keep the property and date renderer on the same Repeat Item token.
    # This avoids depending on the output of a separate If action.
    message_date = output(loop, "Repeat Item", field("date"), {
        "Type": "WFDateFormatVariableAggrandizement",
        "WFDateFormatStyle": "ISO 8601", "WFISO8601IncludeTime": True,
    })

    def project_list(path, columns):
        # Encode projections individually so display labels containing commas,
        # quotes or newlines cannot change the array boundaries.
        uid = str(uuid.uuid5(NAMESPACE, ".".join(path))).upper()
        each = action("repeat.each", GroupingIdentifier=uid, WFControlFlowMode=0,
                      WFInput=attachment(item(*path)))

        def value(*steps):
            return text(output(each, "Repeat Item 2", *steps))

        entry = action("dictionary", WFItems=dictionary({k: value(*steps) for k, steps in columns.items()}))
        action("gettext", WFTextActionText=text(output(entry, "Dictionary")))
        results = action("repeat.each", GroupingIdentifier=uid, WFControlFlowMode=2)
        joined = action("text.combine", text=attachment(output(results, "Repeat Results")), WFTextSeparator="New Lines")
        return text(output(joined, "Combined Text"))

    def coerce(kind):
        return {"Type": "WFCoercionVariableAggrandizement", "CoercionItemClass": kind}

    def contact(*path):
        # Only use the person supplied with this result. Never search Contacts.
        return {key: text(output(loop, "Repeat Item", *(field(k) for k in path), field("person"),
                                 *steps)) for key, steps in person_fields.items()}

    string = coerce("WFStringContentItem")
    person_fields = {"display": [string]}
    for key, prop in [("phones", "Phone Numbers"), ("emails", "Email Addresses")]:
        person_fields[key] = [coerce("WFContactContentItem"),
                              {"Type": "WFPropertyVariableAggrandizement", "PropertyName": prop}, string]
    file_fields = {key: [coerce("WFGenericFileContentItem"),
                         {"Type": "WFPropertyVariableAggrandizement", "PropertyName": prop}, string]
                   for key, prop in [("name", "Name"), ("extension", "File Extension"), ("size", "File Size")]}

    # Cap optional excerpts before escaping them twice. A full-size text
    # message is still exported as the primary body when it is the repeat item.
    def excerpt(*path):
        match = action("text.match", text=as_text(*path), WFMatchTextPattern=r"(?s)\A.{0,1024}")
        return text(output(match, "Matches"))

    reference = {k: as_text("referencedMessage", k)
                 for k in ("GUID", "transferGUID", "messageType", "subject", "date")}
    reference["body"] = excerpt("referencedMessage", "body")
    conversation = {k: as_text("conversation", k) for k in (
        "conversationGUID", "conversationName", "displayName", "dateLastActive")}
    conversation["previewText"] = excerpt("conversation", "previewText")

    props = {name: as_text(name) for name in (
        "GUID", "transferGUID", "messageType", "subject", "service", "messageEffect",
        "reaction", "notificationIdentifier")}
    props.update({
        "author": dictionary(contact("author")),
        "isRead": as_text("isRead"),
        "attributes": project_list(("attributes",), {"value": [string]}),
        "referencedGUID": as_text("referencedMessage", "GUID"),
        "referencedMessage": dictionary(reference),
        "attachments": project_list(("attachments",), file_fields),
        "audioMessage": project_list(("audioMessage",), file_fields),
        "customAttachments": project_list(("customAttachments",), {
            k: [field(k), string] for k in ("sourceName", "description")}),
        "locations": project_list(("locations",), {"place": [string]}),
        "links": project_list(("links",), {"url": [coerce("WFURLContentItem"), string]}),
        "recipients": project_list(("conversation", "recipients"), {
            k: [field("person"), *steps] for k, steps in person_fields.items()}),
        "conversationAttributes": project_list(("conversation", "attributes"), {"value": [string]}),
        # Project the entity itself, never the body or an embedded link.
        "messageURL": text(output(loop, "Repeat Item", coerce("WFURLContentItem"), string)),
        # A conversation URL can carry the original groupid when the GUID is blank.
        "conversationURL": text(output(loop, "Repeat Item", field("conversation"),
                                       coerce("WFURLContentItem"), string)),
        "conversation": dictionary(conversation),
        "conversationIsRead": as_text("conversation", "isRead"),
    })
    # Keep metadata as a dictionary so its JSON does not incur another layer of escaping.
    record = action("dictionary", WFItems=dictionary({
        "date": text(message_date),
        "body": as_text("body"),
        "sender": as_text("author"),
        "properties": dictionary(props),
        "conversation_id": as_text("conversation", "conversationGUID"),
    }))
    serialized = action("gettext", WFTextActionText=text(output(record, "Dictionary")))
    # Only match generated ASCII keys at object boundaries. JSON escapes quotes
    # in body text and JSON-lines values, so neither can mimic a member here.
    # Nested projections contain only text. A missing referenced message can
    # therefore be dropped as a unit without touching an attachment list.
    key = r'\s*"[A-Za-z_][A-Za-z0-9_]*"\s*:\s*'
    blank = r'(?:""|null)'
    # Two fixed levels: record -> properties -> optional dictionary. No
    # recursive pattern or unescaping of strings supplied by the phone.
    for _ in range(2):
        member = key + blank + r'\s*'
        empty_object = r'\{\s*(?:' + member + r'(?:,' + member + r')*)?\}'
        blank = '(?:' + blank + '|' + empty_object + ')'
    member = key + blank + r'\s*'
    # First remove empty members with a following comma. Then remove the last
    # empty member with its preceding comma, or leave {} for a singleton.
    compact = output(serialized, "Text")
    for pattern in (r'(?<=[{,])' + member + ',', r'(?:,|(?<=\{))' + member + r'(?=\})'):
        step = action("text.replace", WFInput=text(compact), WFReplaceTextFind=pattern,
                      WFReplaceTextReplace="", WFReplaceTextRegularExpression=True,
                      WFReplaceTextCaseSensitive=True)
        compact = output(step, "Updated Text")
    action("appendvariable", WFVariableName="Page", WFInput=attachment(compact))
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
    send_page(size, output(loop, "Repeat Index"))
    empty = action("nothing")
    action("setvariable", WFVariableName="Page", WFInput=attachment(output(empty, "Nothing")))
    close(full)
    action("nothing")
    action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=2)
    remaining = action("count", Input=attachment(page), WFCountType="Items")
    tail = condition("tail", output(remaining, "Count"), 2, WFNumberValue=0)
    send_page(remaining, output(total, "Count"))
    close(tail)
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
        ],
    }


if __name__ == "__main__":
    parser = argparse.ArgumentParser()
    parser.add_argument("output", type=Path)
    args = parser.parse_args()
    args.output.write_bytes(plistlib.dumps(build(), fmt=plistlib.FMT_BINARY, sort_keys=True))
