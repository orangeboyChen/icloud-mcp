#!/usr/bin/env python3
"""Produce a credential-free Shortcuts workflow for local signing on macOS."""
import argparse
from datetime import datetime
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

    # Only the two server UTC inputs cross a text boundary. The system date
    # detector can discard the zone on six fractional digits. Normalize that
    # wire suffix before parsing, never stringify an intermediate search date.
    def window_date(key):
        utc = action("text.replace", WFInput=text(read_window(key)), WFReplaceTextFind=r"\.[0-9]+Z\z",
                     WFReplaceTextReplace="Z", WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
        parsed = action("date", WFDateActionMode="Specified Date", WFDateActionDate=text(output(utc, "Updated Text")))
        return output(parsed, "Date")


    def reset(name):
        empty = action("nothing")
        action("setvariable", WFVariableName=name, WFInput=attachment(output(empty, "Nothing")))

    def condition(label, ref, comparison, **params):
        # Variables set in opposite branches do not carry a static type
        # on every importer. A Number action fixes the comparison operand.
        if ref["Type"] == "Variable":
            concrete = action("number", WFNumberActionNumber=attachment(ref))
            ref = output(concrete, "Number")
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

    def decimal(ref):
        # Strip grouping only from Count tokens. The POST gate still demands
        # ASCII integers, so unexpected locale output cannot change a cursor.
        clean = action("text.replace", WFInput=text(ref),
                       WFReplaceTextFind=r"(?<=[0-9])[,.'’\u066c\s](?=[0-9]{2,3}(?:[^0-9]|$))",
                       WFReplaceTextReplace="", WFReplaceTextRegularExpression=True,
                       WFReplaceTextCaseSensitive=True)
        return output(clean, "Updated Text")

    def calendar_shift(label, date):
        # iOS can import generated Adjust Date quantities as zero. Use the
        # same calendar components as the offline week query instead.
        stamp = output(action("gettext", WFTextActionText=text(iso(date))), "Text")
        pattern = (r"\A([0-9]{4})-([0-9]{2})-([0-9]{2})T([0-9]{2}):([0-9]{2}):([0-9]{2})"
                   r"(Z|[+-][0-9]{2}:[0-9]{2})\z")

        def extract(group):
            node = action("text.replace", WFInput=text(stamp), WFReplaceTextFind=pattern,
                          WFReplaceTextReplace=f"${group}", WFReplaceTextRegularExpression=True,
                          WFReplaceTextCaseSensitive=True)
            return output(node, "Updated Text")

        fields = ("Year", "Month", "Day", "Hour", "Minute", "Second")
        for index, name in enumerate(fields, 1):
            assign(name, output(action("number", WFNumberActionNumber=text(extract(index))), "Number"))
        zone = extract(7)

        def equal(name, n, key):
            return condition(label + "-" + key, variable(name), 4, WFNumberValue=n)

        def change(name, n):
            assign(name, math(variable(name), "+" if n > 0 else "-", abs(n)))

        def month_length():
            assign("MonthDays", number_value(31))
            for month in (4, 6, 9, 11):
                short = equal("Month", month, f"short-{month}")
                assign("MonthDays", number_value(30))
                close(short)
            feb = equal("Month", 2, "february")
            assign("MonthDays", number_value(28))
            leap_year = r"\A(?:[0-9]{2}(?:0[48]|[2468][048]|[13579][26])|(?:[02468][048]|[13579][26])00)\z"
            leap = require_one(label + "-leap", matches(text(decimal(variable("Year"))), leap_year))
            assign("MonthDays", number_value(29))
            close(leap)
            close(feb)

        if label == "week":
            change("Day", -7)
            same = positive(label + "-same-month", variable("Day"))
            action("nothing")
            action("conditional", GroupingIdentifier=same, WFControlFlowMode=1)
            change("Month", -1)
            january = equal("Month", 0, "january")
            assign("Month", number_value(12))
            change("Year", -1)
            close(january)
            month_length()
            assign("Day", math(variable("Day"), "+", variable("MonthDays")))
            close(same)
        else:
            if label == "ceil":
                change("Second", 1)
            else:
                for ms, field_name in ((86400000, "Day"), (3600000, "Hour"), (60000, "Minute"), (1000, "Second")):
                    chosen = equal("Step", ms, field_name)
                    change(field_name, 1)
                    close(chosen)
                half = equal("Step", 500, "half")
                mod = action("math", WFInput=attachment(micros(date)), WFMathOperation="…",
                             WFScientificMathOperation="Modulus", WFScientificMathOperand=1000000)
                whole = condition(label + "-whole", output(mod, "Calculation Result"), 4, WFNumberValue=0)
                # Date parses ISO text at whole seconds. Only the dense
                # midpoint needs a fractional native anchor. Verify its
                # offset against the step before allowing a Find.
                anchor = text("1970-01-01T00:00:00.500Z")
                anchor["WFPreprocessedDate"] = datetime(1970, 1, 1, 0, 0, 0, 500000)
                base = action("date", WFDateActionMode="Specified Date", WFDateActionDate=anchor)
                shifted = action("adjustdate", WFDate=text(output(base, "Date")), WFAdjustOperation="Add",
                                 WFDuration={"WFSerializationType": "WFQuantityFieldValue",
                                             "Value": {"Unit": "sec", "Magnitude": seconds(origin, date)}})
                assign("Midpoint", output(shifted, "Adjusted Date"))
                action("conditional", GroupingIdentifier=whole, WFControlFlowMode=1)
                change("Second", 1)
                close(whole)
                close(half)
            for unit, limit, parent in (("Second", 60, "Minute"), ("Minute", 60, "Hour"), ("Hour", 24, "Day")):
                carry = equal(unit, limit, "carry-" + unit)
                assign(unit, number_value(0))
                change(parent, 1)
                close(carry)
            month_length()
            overflow = positive(label + "-overflow", math(variable("Day"), "-", variable("MonthDays")))
            assign("Day", number_value(1))
            change("Month", 1)
            december = equal("Month", 13, "december")
            assign("Month", number_value(1))
            change("Year", 1)
            close(december)
            close(overflow)

        def padded(name):
            node = action("text.replace", WFInput=text("0", variable(name)), WFReplaceTextFind=r"\A.*([0-9]{2})\z",
                          WFReplaceTextReplace="$1", WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
            return output(node, "Updated Text")

        wire = text(decimal(variable("Year")), "-", padded("Month"), "-", padded("Day"), "T",
                    padded("Hour"), ":", padded("Minute"), ":", padded("Second"), zone)
        parsed = action("date", WFDateActionMode="Specified Date", WFDateActionDate=wire)
        result = output(parsed, "Date")
        if label == "advance":
            assign("Candidate", result)
            midpoint = equal("Step", 500, "use-midpoint")
            first_half = condition(label + "-first-half", output(mod, "Calculation Result"), 4, WFNumberValue=0)
            assign("Candidate", variable("Midpoint"))
            close(first_half)
            close(midpoint)
            return variable("Candidate")
        return result

    def seconds(lower, upper):
        span = action("gettimebetweendates", WFTimeUntilFromDate=text(lower),
                      WFInput=text(upper), WFTimeUntilUnit="Seconds")
        return output(span, "Time Between Dates")

    def number_value(n):
        return output(action("number", WFNumberActionNumber=n), "Number")

    def fail(stage):
        action("showresult", Text=text(
            "Incomplete search. No records sent.\nStage: ", stage,
            "\nSearches: ", variable("Searches"), "\nSpan (s): ", variable("Span"),
            "\nStep limit (ms): ", variable("Step"), "\nLast result: ", variable("Found"),
            "\nCompleted ranges: ", count_items(variable("Ranges")),
            "\nAdvanced (ms): ", variable("Advanced"),
            "\nRetrieved: ", count_items(variable("Retrieved")),
            "\nSelected: ", count_items(variable("Selected"))))
        action("nothing")
        action("exit")

    def iso(ref):
        return dict(ref, Aggrandizements=ref.get("Aggrandizements", []) + [{
            "Type": "WFDateFormatVariableAggrandizement",
            "WFDateFormatStyle": "ISO 8601", "WFISO8601IncludeTime": True,
        }])

    def math(left, op, right):
        operand = attachment(right) if isinstance(right, dict) else right
        node = action("math", WFInput=attachment(left), WFMathOperation=op, WFMathOperand=operand)
        return output(node, "Calculation Result")

    def positive(label, ref):
        # Calculate can yield numbers or measurements. Give If a concrete
        # Number token so its numeric comparison survives action import.
        typed = action("number", WFNumberActionNumber=attachment(ref))
        return condition(label, output(typed, "Number"), 2, WFNumberValue=0)

    def micros(date):
        # Seconds drops fractions. Total Time coerced to Number preserves the
        # native NSDate interval. Round only after scaling to Postgres ticks.
        interval = action("gettimebetweendates", WFTimeUntilFromDate=text(origin),
                          WFInput=text(date), WFTimeUntilUnit="Total Time")
        numeric = {"Type": "WFCoercionVariableAggrandizement", "CoercionItemClass": "WFNumberContentItem"}
        raw = output(interval, "Time Between Dates", numeric)
        scalar = action("number", WFNumberActionNumber=attachment(raw))
        scaled = math(output(scalar, "Number"), "×", 1000000)
        rounded = action("round", WFInput=attachment(scaled), WFRoundTo="Ones Place", WFRoundMode="Normal")
        return output(rounded, "Rounded Number")

    def fraction(key):
        # Go's RFC3339Nano omits trailing zeroes. Pad on the right so .5,
        # .500 and .500000 all have the same integer microsecond value.
        raw = action("text.replace", WFInput=text(read_window(key)),
                     WFReplaceTextFind=r"\A[^.\n]+(?:\.([0-9]{1,6}))?Z\z", WFReplaceTextReplace="$1",
                     WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
        padded = action("text.replace", WFInput=text(output(raw, "Updated Text"), "000000"),
                        WFReplaceTextFind=r"\A([0-9]{6})[0-9]*\z", WFReplaceTextReplace="$1",
                        WFReplaceTextRegularExpression=True, WFReplaceTextCaseSensitive=True)
        six = output(padded, "Updated Text")
        return output(action("number", WFNumberActionNumber=text(six)), "Number")

    def wire_date(stamp, ticks):
        # ISO 8601 in Shortcuts emits whole seconds. Restore all six places
        # using the same ticks that passed the signed-window check.
        mod = action("math", WFInput=attachment(ticks), WFMathOperation="…",
                     WFScientificMathOperation="Modulus", WFScientificMathOperand=1000000)
        padded = decimal(math(output(mod, "Calculation Result"), "+", 1000000))
        digits = matches(text(padded), r"(?<=\A1)[0-9]{6}\z")
        formatted = require_one("ascii-date", digits)
        action("conditional", GroupingIdentifier=formatted, WFControlFlowMode=1)
        fail("invalid timestamp precision")
        close(formatted)
        stamp_text = action("text.replace", WFInput=text(iso(stamp)),
                            WFReplaceTextFind=r"(?:\.[0-9]+)?(?=Z\z|[+-][0-9]{2}:[0-9]{2}\z)",
                            WFReplaceTextReplace=text(".", digits), WFReplaceTextRegularExpression=True,
                            WFReplaceTextCaseSensitive=True)
        return output(stamp_text, "Updated Text")

    # Explicit variables avoid implicit Repeat Results carrying rejected entities.
    for bucket in ("Ranges", "Retrieved", "GroupID", "Format", "Multiple", "Unlisted", "Ambiguous", "NoIdentity", "Selected"):
        reset(bucket)
    selected = {"Type": "Variable", "VariableName": "Selected"}
    # The signed token stays unchanged. Limit only an empty timeline.
    one = action("gettext", WFTextActionText=text("1"))
    zero = number_value(0)
    for name in ("Searches", "Span", "Step", "Found", "Level", "Advanced"):
        assign(name, zero)
    source = action("date", WFDateActionMode="Specified Date", WFDateActionDate=text("1970-01-01T00:00:00Z"))
    origin = output(source, "Date")
    for k in ("from", "until"):
        valid_wire = require_one("rfc3339-" + k, matches(text(read_window(k)),
            r"\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,6})?Z\z"))
        action("conditional", GroupingIdentifier=valid_wire, WFControlFlowMode=1)
        fail("invalid " + k + " field")
        close(valid_wire)
    start, until = window_date("from"), window_date("until")
    end_fraction = fraction("until")
    floor_end = until
    end_ticks = math(micros(floor_end), "+", end_fraction)
    assign("Stop", floor_end)
    partial = condition("partial-end", end_fraction, 2, WFNumberValue=0)
    assign("Stop", calendar_shift("ceil", floor_end))
    close(partial)
    until = variable("Stop")
    sentinel = action("gettext", WFTextActionText=text(read_window("from")))
    epoch = condition("bootstrap", output(sentinel, "Text"), 4, WFConditionalActionString="1970-01-01T00:00:00Z")
    # First sync is constructed, never inferred from elapsed-time rounding.
    assign("Lower", calendar_shift("week", floor_end))
    assign("Bootstrap", number_value(1))
    assign("Span", number_value(604800))
    # Plan the week independently of the native duration conversion.
    assign("Remaining", number_value(604800000000))
    tail = positive("bootstrap-tail", end_fraction)
    assign("Remaining", number_value(604801000000))
    close(tail)
    assign("FirstTick", math(end_ticks, "-", 604800000000))
    action("conditional", GroupingIdentifier=epoch, WFControlFlowMode=1)
    assign("Bootstrap", zero)
    assign("Lower", start)
    assign("Span", seconds(start, floor_end))
    assign("FirstTick", math(micros(start), "+", fraction("from")))
    reversed_range = positive("reversed", math(variable("FirstTick"), "-", end_ticks))
    fail("reversed window")
    close(reversed_range)
    assign("Remaining", math(micros(variable("Stop")), "-", micros(start)))
    close(epoch)
    lower, upper = variable("Lower"), variable("Upper")
    for label, bound in (("from", lower), ("until", until)):
        present = require_one("valid-" + label, bound)
        action("conditional", GroupingIdentifier=present, WFControlFlowMode=1)
        fail("missing " + label + " bound")
        close(present)
    # Use integer microseconds for cursor decisions. Get Time Between Dates
    # in Seconds is a duration token, not a portable If comparison operand.
    # Wide bounds cover the whole-second Find predicate. Signed bounds
    # (FirstTick / end_ticks) still govern what is serialized.
    stop_tick = micros(until)
    scan = str(uuid.uuid5(NAMESPACE, "scan-ranges")).upper()
    reset("Attempts")
    action("repeat.count", GroupingIdentifier=scan, WFControlFlowMode=0, WFRepeatCount=512)
    # A previous Set Variable may have retained the prior cursor across
    # Repeat. Verify coverage again before another Find or a final receipt.
    observed = math(stop_tick, "-", micros(lower))
    drift = math(observed, "-", variable("Remaining"))
    consistent = condition("consistent-range", output(action("number", WFNumberActionNumber=attachment(drift)), "Number"),
                           4, WFNumberValue=0)
    action("conditional", GroupingIdentifier=consistent, WFControlFlowMode=1)
    fail("cursor and remaining span disagree")
    close(consistent)
    steps = (86400, 3600, 60, 1, 0.5)
    for level, duration in enumerate(steps):
        choose = condition(f"step-{level}", variable("Level"), 4, WFNumberValue=level)
        assign("Step", number_value(int(duration * 1000)))
        close(choose)
    calendar_shift("advance", lower)

    # Save the arithmetic result once, before either branch mutates the
    # range. The same immutable token owns the edge and selects the final POST.
    present = require_one("native-candidate", variable("Candidate"))
    action("conditional", GroupingIdentifier=present, WFControlFlowMode=1)
    fail("missing candidate")
    close(present)
    step_ticks = math(variable("Step"), "×", 1000)
    after = math(variable("Remaining"), "-", step_ticks)
    more = positive("more-ranges", after)
    assign("Upper", variable("Candidate"))
    action("conditional", GroupingIdentifier=more, WFControlFlowMode=1)
    assign("Upper", until)
    close(more)

    # Verify the actual Date advanced by exactly the requested step before
    # querying. A stale Date must never consume hundreds of identical searches.
    progress_gate = positive("nonfinal-check", after)
    actual_step = math(micros(upper), "-", micros(lower))
    moving = positive("moving", actual_step)
    action("conditional", GroupingIdentifier=moving, WFControlFlowMode=1)
    fail("date did not advance by step")
    close(moving)
    delta = math(actual_step, "-", step_ticks)
    exact = condition("expected-step", output(action("number", WFNumberActionNumber=attachment(delta)), "Number"),
                      4, WFNumberValue=0)
    action("conditional", GroupingIdentifier=exact, WFControlFlowMode=1)
    fail("date did not advance by step")
    close(exact)
    close(progress_gate)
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

    result_count = count_items(output(found, "Messages"))
    action("appendvariable", WFVariableName="Attempts", WFInput=attachment(output(one, "Text")))
    assign("Searches", count_items(variable("Attempts")))
    assign("Found", result_count)
    saturated = condition("saturated", result_count, 2, WFNumberValue=499)
    # Never stage a capped result. Retry from the same lower bound.
    for level in reversed(range(len(steps))):
        retry = condition(f"retry-{level}", variable("Level"), 4, WFNumberValue=level)
        if level == len(steps) - 1:
            fail("result cap at minimum step")
        else:
            assign("Level", number_value(level + 1))
        close(retry)
    action("conditional", GroupingIdentifier=saturated, WFControlFlowMode=1)

    # Own [lower, upper) until the inclusive final interval. Compare typed
    # message instants at the same precision used for signed bounds.
    edge_tick = micros(upper)
    next_range = positive("nonfinal-edge", after)
    assign("Exclusive", edge_tick)
    action("conditional", GroupingIdentifier=next_range, WFControlFlowMode=1)
    assign("Exclusive", math(edge_tick, "+", 1))
    close(next_range)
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

    # Retain the entity Date as a Date for the comparison. ISO is wire-only.
    dated = require_one("date-present", item("date"))
    action("conditional", GroupingIdentifier=dated, WFControlFlowMode=1)
    fail("missing message date")
    close(dated)
    row_tick = micros(item("date"))
    hits_edge = positive("right-edge", math(math(row_tick, "-", variable("Exclusive")), "+", 1))
    action("nothing")
    action("conditional", GroupingIdentifier=hits_edge, WFControlFlowMode=1)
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
    # Keep localized Count rendering out of the contact proof as well.
    single = condition("one-recipient", output(recipients, "Count"), 4, WFNumberValue=1)
    assign("Recipients", output(one, "Text"))
    action("conditional", GroupingIdentifier=single, WFControlFlowMode=1)
    assign("Recipients", output(action("gettext", WFTextActionText=text("0")), "Text"))
    close(single)
    proof = text(output(normalized, "Text"), "\n", variable("Recipients"), "\n", display, "\n",
                 plain("conversation", "conversationName"), "\n", plain("conversation", "conversationGUID"),
                 "\n", plain("service"), "\n", normalize(text(phones)))
    allowed = require_one("authorized", matches(text(output(normalized, "Text"), "\n", listed), ALLOWED))
    verified = require_one("confirmed-handle", matches(proof, EVIDENCE))

    # The search predicate covers whole seconds. Before reading Body,
    # enforce both signed edges on the original typed message timestamp.
    tick = row_tick
    before_start = positive("before-start", math(variable("FirstTick"), "-", tick))
    action("nothing")
    action("conditional", GroupingIdentifier=before_start, WFControlFlowMode=1)
    after_end = positive("after-end", math(tick, "-", end_ticks))
    action("nothing")
    action("conditional", GroupingIdentifier=after_end, WFControlFlowMode=1)
    message_date = wire_date(item("date"), tick)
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
            "datePrecision": text("microseconds"),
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
    close(after_end)
    close(before_start)
    reject_else(verified, "Ambiguous")
    reject_else(allowed, "Unlisted")
    close(multiple)
    reject_else(address_ok, "Format")
    reject_else(valid_url, "GroupID")
    reject_else(known, "Ambiguous")
    close(hits_edge)
    action("nothing")
    action("repeat.each", GroupingIdentifier=group, WFControlFlowMode=2)

    action("appendvariable", WFVariableName="Ranges", WFInput=attachment(output(one, "Text")))
    # An empty successful range advances exactly like any other. A capped
    # attempt never changes the remaining duration or stages any result.
    advance = positive("continue-range", after)
    assign("Lower", upper)
    assign("Remaining", after)
    assign("Advanced", math(variable("Advanced"), "+", variable("Step")))
    # ISO calendar fields have whole-second precision. Finish the second
    # before widening from a midpoint to a daily step.
    remainder = action("math", WFInput=attachment(edge_tick), WFMathOperation="…",
                       WFScientificMathOperation="Modulus", WFScientificMathOperand=1000000)
    at_half = condition("finish-second", output(remainder, "Calculation Result"), 4, WFNumberValue=500000)
    assign("Level", number_value(len(steps) - 1))
    action("conditional", GroupingIdentifier=at_half, WFControlFlowMode=1)
    assign("Level", zero)
    close(at_half)
    action("conditional", GroupingIdentifier=advance, WFControlFlowMode=1)
    # Prove completion independently of the branch which selected Upper.
    # Even a bad numeric If must not turn one wide Find into a week of coverage.
    width = math(edge_tick, "-", micros(lower))
    unchecked = math(variable("Remaining"), "-", width)
    covered = condition("covered-tail", output(action("number", WFNumberActionNumber=attachment(unchecked)), "Number"),
                        4, WFNumberValue=0)
    action("conditional", GroupingIdentifier=covered, WFControlFlowMode=1)
    fail("uncovered tail")
    close(covered)
    excess = positive("oversized-tail", math(width, "-", step_ticks))
    fail("oversized final interval")
    close(excess)
    bootstrap = condition("verify-bootstrap", variable("Bootstrap"), 4, WFNumberValue=1)
    enough = condition("minimum-week", count_items(variable("Ranges")), 2, WFNumberValue=6)
    action("conditional", GroupingIdentifier=enough, WFControlFlowMode=1)
    fail("fewer than seven completed ranges")
    close(enough)
    close(bootstrap)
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
        # Only display validated counters from a final receipt. Older
        # servers return inserted without a batch number.
        def counter(key):
            node = action("text.replace", WFInput=text(response),
                          WFReplaceTextFind=r'\A[\s\S]*"' + key + r'"\s*:\s*([0-9]+)[\s\S]*\z',
                          WFReplaceTextReplace="$1", WFReplaceTextRegularExpression=True,
                          WFReplaceTextCaseSensitive=True)
            return output(node, "Updated Text")

        inserted = counter("inserted")
        status = action("gettext", WFTextActionText=text("committed\nInserted: ", inserted))
        assign("Receipt", output(status, "Text"))
        numbered = require_one(label + "-numbered", matches(text(response), r'"batch_id"\s*:\s*[1-9][0-9]*\s*[,}]'))
        status = action("gettext", WFTextActionText=text(variable("Receipt"), "\nBatch ID: ", counter("batch_id")))
        assign("Receipt", output(status, "Text"))
        close(numbered)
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
    empty_gate = condition("empty", output(total, "Count"), 4, WFNumberValue=0)
    post("zero", zero_text, zero_text, text(""), paged=False)
    close(empty_gate)

    # Show only local counters and fixed statuses after the last attempt.
    debug = require_one("diagnostics", matches(text(output(diagnostics, "Text")), r"\AON\z"))

    def bucket_size(bucket):
        return count_items(variable(bucket))

    summary = text("Retrieved: ", bucket_size("Retrieved"),
                   "\nSearches: ", variable("Searches"), "\nSpan (s): ", variable("Span"),
                   "\nCompleted ranges: ", bucket_size("Ranges"),
                   "\nLast step limit (ms): ", variable("Step"), "\nLast result: ", variable("Found"),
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
    action("nothing")
    action("exit")
    close(advance)
    close(saturated)
    action("nothing")
    action("repeat.count", GroupingIdentifier=scan, WFControlFlowMode=2)
    fail("search budget exhausted")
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
