"""Check the unsigned artifact without access to Shortcuts or any private messages."""
import json
import plistlib
import re
import subprocess
import sys
import tempfile
import unittest
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]


def children(value):
    yield value
    if isinstance(value, dict):
        for child in value.values():
            yield from children(child)
    if isinstance(value, list):
        for child in value:
            yield from children(child)


class ShortcutTest(unittest.TestCase):
    @classmethod
    def setUpClass(cls):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "Messages.unsigned.shortcut"
            subprocess.check_call([sys.executable, ROOT / "shortcuts/build.py", path])
            cls.data = path.read_bytes()
            cls.template = plistlib.loads(cls.data)
        cls.actions = cls.template["WFWorkflowActions"]

    def test_only_the_placeholder_destination_and_ingest_key(self):
        questions = self.template["WFWorkflowImportQuestions"]
        self.assertEqual(len(questions), 4)
        self.assertTrue(questions[0]["DefaultValue"].endswith(".invalid"))
        self.assertIn("INGEST", questions[1]["DefaultValue"])
        for q in questions:
            config = self.actions[q["ActionIndex"]]["WFWorkflowActionParameters"]
            self.assertEqual(config[q["ParameterKey"]]["Value"]["string"], q["DefaultValue"])
        self.assertNotIn("MCP_API_KEY", str(self.template))
        self.assertNotIn("WFWorkflowTriggers", self.template)
        self.assertEqual(questions[2]["DefaultValue"], "OFF")

    def test_variable_links_and_device_properties(self):
        seen = set()
        properties = set()
        for action in self.actions:
            args = action["WFWorkflowActionParameters"]
            for ref in children(args):
                if not isinstance(ref, dict):
                    continue
                if ref.get("Type") == "ActionOutput":
                    self.assertIn(ref["OutputUUID"], seen)
                if "PropertyName" in ref:
                    properties.add(ref["PropertyName"])
                for k, v in ref.get("attachmentsByRange", {}).items():
                    i = int(k.strip("{}").split(",")[0])
                    self.assertEqual(ref["string"][i], "\ufffc")
            self.assertNotIn(args["UUID"], seen)
            seen.add(args["UUID"])
        self.assertEqual(properties, {"date", "body", "author", "person", "Phone Numbers",
                                      "GUID", "conversation", "recipients", "displayName",
                                      "conversationGUID", "conversationName", "service"})

    def test_find_and_wire_shape(self):
        by_name = [(a["WFWorkflowActionIdentifier"], a["WFWorkflowActionParameters"]) for a in self.actions]
        search, = [p for name,p in by_name if name.endswith(".MessageEntity")]
        self.assertEqual(search["AppIntentDescriptor"]["BundleIdentifier"],"com.apple.MobileSMS")
        self.assertFalse(search["WFContentItemLimitEnabled"])
        predicate, = search["WFContentItemFilter"]["Value"]["WFActionParameterFilterTemplates"]
        self.assertEqual((predicate["Property"],predicate["Operator"]),("date",1003))
        self.assertEqual(set(predicate["Values"]),{"Date","AnotherDate"})
        get, post, tail, empty = [p for name,p in by_name if name.endswith(".downloadurl")]
        self.assertEqual([get["WFHTTPMethod"],post["WFHTTPMethod"]],["GET","POST"])
        self.assertEqual(get["WFHTTPHeaders"],post["WFHTTPHeaders"])
        self.assertEqual(post["WFHTTPBodyType"],"JSON")
        self.assertEqual([p["WFControlFlowMode"] for name,p in by_name if name.endswith(".repeat.each")],[0, 2, 0, 2])
        def keys(value):
            return {x["WFKey"]["Value"]["string"] for x in value["Value"]["WFDictionaryFieldValueItems"]}
        self.assertEqual(keys(post["WFJSONValues"]),{"count","records","window","end","total"})
        self.assertEqual(keys(tail["WFJSONValues"]),keys(post["WFJSONValues"]))
        self.assertEqual(keys(empty["WFJSONValues"]),{"count","records","window"})
        *_, record = [p for name,p in by_name if name.endswith(".dictionary") and "WFItems" in p]
        self.assertEqual(keys(record["WFItems"]), {"date", "body", "properties"})

    def test_rules(self):
        def accepted(handle, label="plain text", listed="OFF", **extra):
            return bool(simulate(self.actions, [fixture(handle, label, **extra)], listed)[0]["records"])

        for code in ("78901", "90001", "10600000000"):
            self.assertTrue(accepted(code))
        local = "01200000000"
        international = "+86 (12) 0000 0000"
        self.assertTrue(accepted(local, listed="123\n" + international, phone=international))
        self.assertTrue(accepted(international, listed=local))
        self.assertTrue(accepted("123", listed="123"))
        self.assertFalse(accepted(local, "【Fixture银行】text"))
        for code in ("", "123", "9000000", "chat12345", "13100000000", local):
            self.assertFalse(accepted(code, listed="13100000000\n012000000001"))
        for label in ("", "【】", "【 】", "text【Fixture】", "\n【Fixture】", "[Fixture]", " 【Fixture】"):
            self.assertTrue(accepted("78901", label))
        direct = "SMS;-;78901"
        for extra in (dict(phone=""), dict(display=""), dict(phone="", display="", guid=direct),
                      dict(phone="", recipients=[], service="SMS"),
                      dict(phone="", recipients=[], display="", guid=direct)):
            self.assertTrue(accepted("78901", **extra), extra)
        for extra in (dict(phone="99999"), dict(phone="78901\n12345"), dict(phone="", display=""),
                      dict(phone="", service="iMessage"), dict(recipients=[]), dict(recipients=[1, 2]),
                      dict(phone="", recipients=[], service=""), dict(phone="", display="99999"),
                      dict(phone="", name="Group"), dict(guid="SMS;+;chat000"),
                      dict(phone="99999", guid=direct, recipients=[])):
            self.assertFalse(accepted("78901", **extra), extra)

    def test_local_counts(self):
        tag = "【Fixture】synthetic"
        rows = [fixture("123", "excluded"), fixture("chat12345", tag),
                fixture("13100000000", tag), fixture("78901", tag, recipients=[1, 2]),
                fixture("78901", tag, phone="", display=""), fixture("78901", tag, phone="")]
        rows[-1].pop("author")
        rows[-1]["conversation"].pop("recipients")
        rows[-1]["service"] = "SMS"
        reports = []
        posts = simulate(self.actions, rows, "OFF", reports)
        self.assertEqual(reports, ["Retrieved: 6\nSearches: 1\nChat ID: 1\nOutside number format: 1\n"
                                   "Multiple recipients: 1\nNot on allowed list: 1\n"
                                   "Missing or conflicting metadata: 1\nAccepted: 1"])
        self.assertEqual(posts, simulate(self.actions, rows, "OFF"))
        self.assertEqual(posts[0]["total"], "1")
        reports.clear()
        simulate(self.actions, [], "OFF", reports)
        self.assertEqual(re.findall(r"[0-9]+", reports[0]), ["0", "1"] + ["0"] * 6)

    def test_capped_search(self):
        rows = []
        for i in range(1251):
            row = fixture("78901" if i % 100 == 0 else "123", str(i))
            row["date"] = f"2026-01-01T00:{i//120:02}:{i//2%60:02}Z"
            rows.append(row)
        for length in (499, 500, 501, 1251):
            reports = []
            posts = simulate(self.actions, rows[:length], "OFF", reports)
            bodies = [json.loads(line)["body"] for post in posts for line in post["records"].splitlines()]
            self.assertEqual(bodies, [str(i) for i in range(0, length, 100)])
            self.assertEqual(posts[-1]["end"], posts[-1]["total"])
            self.assertTrue(reports[0].startswith(f"Retrieved: {length}\n"))
            searches = int(re.search(r"Searches: ([0-9]+)", reports[0])[1])
            self.assertEqual(searches > 1, length >= 500)
        reports = []
        self.assertEqual(simulate(self.actions, [rows[0]] * 500, "OFF", reports), [])
        self.assertIn("Incomplete", reports[0])

    def test_filtered_pages(self):
        for n in (0, 1, 3, 4, 5, 8, 9):
            bodies = [f"plain {i}" for i in range(n)]
            rows = [fixture("123", "excluded")]
            for body in bodies:
                rows.extend([fixture("78901", body), fixture("123", "【Fixture】excluded")])
            posts = simulate(self.actions, rows, "OFF")
            if not n:
                self.assertEqual(posts, [{"count": "0", "records": "", "window": "fixture"}])
                continue
            self.assertEqual(len(posts), (n + 3) // 4)
            for i, post in enumerate(posts):
                records = [json.loads(line) for line in post["records"].splitlines()]
                self.assertEqual([r["body"] for r in records], bodies[i*4:i*4+4])
                self.assertEqual((post["count"], post["end"], post["total"]),
                                 (str(len(records)), str(min(n, i*4+4)), str(n)))
                for row in records:
                    self.assertEqual(row["properties"], {"conversationURL": "sms://open?groupid=78901",
                                                         "GUID": "", "messageURL": ""})


def fixture(handle, body, *, phone=None, display=None, recipients=None, name="", guid="", service=""):
    return {"body": body, "service": service,
            "author": {"person": {"Phone Numbers": handle if phone is None else phone}},
            "conversation": {"url": "sms://open?groupid=" + handle, "conversationGUID": guid,
                             "recipients": [1] if recipients is None else recipients,
                             "conversationName": name, "displayName": handle if display is None else display}}


def simulate(actions, messages, listed, reports=None):
    """Exercise the emitted graph with synthetic projections and in-memory HTTP sinks."""
    outputs, variables, posts = {}, {}, []
    graph = [(a["WFWorkflowActionIdentifier"].split("actions.")[-1], a["WFWorkflowActionParameters"])
             for a in actions]
    ends = {p["GroupingIdentifier"]: i for i, (_, p) in enumerate(graph) if p.get("WFControlFlowMode") == 2}

    alternatives = {p["GroupingIdentifier"]: i for i, (_, p) in enumerate(graph) if p.get("WFControlFlowMode") == 1}

    def resolve(ref):
        if ref["Type"] == "Variable":
            return variables[ref["VariableName"]]
        value = outputs[ref["OutputUUID"]]
        if ref["OutputName"] == "Repeat Index":
            return value[0]
        if ref["OutputName"] == "Repeat Item":
            value = value[1]
        for prop in ref.get("Aggrandizements", []):
            if "PropertyName" in prop:
                value = value.get(prop["PropertyName"], "") if value else ""
            elif prop.get("CoercionItemClass") == "WFURLContentItem":
                value = value.get("url", "")
            elif "DictionaryKey" in prop:
                value = value[prop["DictionaryKey"]]
        return value

    def render(token):
        data = token["Value"]
        if "WFDictionaryFieldValueItems" in data:
            return {render(f["WFKey"]): render(f["WFValue"]) for f in data["WFDictionaryFieldValueItems"]}
        if "string" not in data:
            return resolve(data)
        result = data["string"]
        refs = data.get("attachmentsByRange", {})
        for key in sorted(refs, key=lambda k: int(k[1:].split(",")[0])):
            ref = refs[key]
            value = resolve(ref)
            if isinstance(value, dict):
                value = json.dumps(value)
            if isinstance(value, list):
                value = "\n".join(value)
            result = result.replace("\ufffc", str(value), 1)
        return result

    def run(begin, stop):
        i = begin
        while i < stop:
            kind, p = graph[i]
            uid = p["UUID"]
            value = []
            if kind in ("repeat.each", "repeat.count", "conditional"):
                end = ends[p["GroupingIdentifier"]]
                if kind == "repeat.count":
                    for iteration in range(1, p["WFRepeatCount"] + 1):
                        outputs[uid] = (iteration, None)
                        run(i + 1, end)
                elif kind == "repeat.each":
                    for index, item in enumerate(render(p["WFInput"]), 1):
                        outputs[uid] = (index, item)
                        run(i + 1, end)
                else:
                    left = render(p["WFInput"]["Variable"])
                    right = p["WFNumberValue"]
                    if {4: left == right, 2: left > right}[p["WFCondition"]]:
                        run(i + 1, alternatives.get(p["GroupingIdentifier"], end))
                    elif p["GroupingIdentifier"] in alternatives:
                        run(alternatives[p["GroupingIdentifier"]] + 1, end)
                i = end
            elif kind.endswith(".MessageEntity"):
                predicate, = p["WFContentItemFilter"]["Value"]["WFActionParameterFilterTemplates"]
                lower = render(predicate["Values"]["Date"])
                upper = render(predicate["Values"]["AnotherDate"])
                value = [row for row in messages if lower <= row.get("date", lower) <= upper][:500]
            elif kind == "getitemfromlist":
                value = render(p["WFInput"])[p["WFItemIndex"] - 1]
            elif kind == "date":
                value = render(p["WFDateActionDate"])
            elif kind == "gettext":
                value = listed if i == 3 else render(p["WFTextActionText"])
                if i == 4 and reports is not None:
                    value = "ON"
            elif kind == "showresult":
                reports.append(render(p["Text"]))
            elif kind == "text.match":
                value = re.findall(p["WFMatchTextPattern"].replace(r"\z", r"\Z"), render(p["text"]))
            elif kind == "text.replace":
                replacement = re.sub(r"\$(\d)", r"\\g<\1>", p["WFReplaceTextReplace"])
                value = re.sub(p["WFReplaceTextFind"], replacement, render(p["WFInput"]))
            elif kind == "count":
                value = len(render(p["Input"]))
            elif kind == "setvariable":
                variables[p["WFVariableName"]] = render(p["WFInput"])
            elif kind == "appendvariable":
                variables[p["WFVariableName"]].append(render(p["WFInput"]))
            elif kind == "dictionary":
                value = render(p["WFItems"])
            elif kind == "text.combine":
                value = "\n".join(render(p["text"]))
            elif kind == "downloadurl":
                if p["WFHTTPMethod"] == "POST":
                    posts.append(render(p["WFJSONValues"]))
                else:
                    value = {"window": "fixture", "from": "1970-01-01T00:00:00Z", "until": "2099-01-01T00:00:00Z"}
            elif kind == "detect.dictionary":
                value = render(p["WFInput"])
            elif kind not in ("comment", "nothing", "date"):
                raise AssertionError(kind)
            outputs[uid] = value
            i += 1

    run(0, len(graph))
    return posts
