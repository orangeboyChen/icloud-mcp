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
        self.assertEqual(len(questions), 2)
        self.assertTrue(questions[0]["DefaultValue"].endswith(".invalid"))
        self.assertIn("INGEST", questions[1]["DefaultValue"])
        for q in questions:
            config = self.actions[q["ActionIndex"]]["WFWorkflowActionParameters"]
            self.assertEqual(config[q["ParameterKey"]]["Value"]["string"], q["DefaultValue"])
        self.assertNotIn("MCP_API_KEY", str(self.template))
        self.assertNotIn("WFWorkflowTriggers", self.template)
        self.assertEqual([v for v in children(self.template) if isinstance(v,str) and "://" in v],
                         [questions[0]["DefaultValue"]]*2)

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
        self.assertEqual(properties, set("""date body author conversation conversationGUID GUID transferGUID
            messageType isRead attributes subject service messageEffect reaction notificationIdentifier
            referencedMessage attachments customAttachments locations audioMessage links recipients person
            sourceName description conversationName displayName previewText dateLastActive
            Name""".split())
            | {"Phone Numbers","Email Addresses","File Extension","File Size"})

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
        self.assertEqual([p["WFControlFlowMode"] for name,p in by_name if name.endswith(".repeat.each")],[0]+[0,2]*8+[2])
        def keys(value):
            return {x["WFKey"]["Value"]["string"] for x in value["Value"]["WFDictionaryFieldValueItems"]}
        self.assertEqual(keys(post["WFJSONValues"]),{"count","records","window","end","total"})
        self.assertEqual(keys(tail["WFJSONValues"]),keys(post["WFJSONValues"]))
        self.assertEqual(keys(empty["WFJSONValues"]),{"count","records","window"})
        *_, record = [p for name,p in by_name if name.endswith(".dictionary") and "WFItems" in p]
        self.assertEqual(keys(record["WFItems"]),{"date","body","sender","properties"})
        self.assertEqual(set(keys(record["WFItems"])),set(json.loads((ROOT/"shortcuts/example.json").read_text())["messages"][0]))

    def test_conversation_url_is_projected_from_the_conversation_entity(self):
        record = [a["WFWorkflowActionParameters"]["WFItems"] for a in self.actions
                  if a["WFWorkflowActionIdentifier"].endswith(".dictionary")
                  and "WFItems" in a["WFWorkflowActionParameters"]][-1]
        items = record["Value"]["WFDictionaryFieldValueItems"]
        props = next(f for f in items if f["WFKey"]["Value"]["string"] == "properties")
        self.assertEqual(props["WFItemType"], 1)
        fields = props["WFValue"]["Value"]["WFDictionaryFieldValueItems"]
        message = next(f for f in fields if f["WFKey"]["Value"]["string"] == "messageURL")
        entity, = message["WFValue"]["Value"]["attachmentsByRange"].values()
        self.assertEqual(entity["OutputName"], "Repeat Item")
        self.assertEqual([step["CoercionItemClass"] for step in entity["Aggrandizements"]],
                         ["WFURLContentItem", "WFStringContentItem"])
        nested = next(f for f in fields if f["WFKey"]["Value"]["string"] == "conversation")
        members = nested["WFValue"]["Value"]["WFDictionaryFieldValueItems"]
        guid = next(f for f in members if f["WFKey"]["Value"]["string"] == "conversationGUID")
        token, = guid["WFValue"]["Value"]["attachmentsByRange"].values()
        self.assertEqual([step["PropertyName"] for step in token["Aggrandizements"][:-1]],
                         ["conversation", "conversationGUID"])
        url = next(f for f in fields if f["WFKey"]["Value"]["string"] == "conversationURL")
        ref, = url["WFValue"]["Value"]["attachmentsByRange"].values()
        prop, url_type, text_type = ref["Aggrandizements"]
        self.assertEqual(prop["PropertyName"], "conversation")
        self.assertEqual(url_type["CoercionItemClass"], "WFURLContentItem")
        self.assertEqual(text_type["CoercionItemClass"], "WFStringContentItem")

    def test_sparse_records_before_paging(self):
        def params(suffix):
            return [a["WFWorkflowActionParameters"] for a in self.actions
                    if a["WFWorkflowActionIdentifier"].endswith("." + suffix)]

        replacements = params("text.replace")
        self.assertEqual(len(replacements), 2)
        previous = params("gettext")[-1]["UUID"]
        for step in replacements:
            ref, = step["WFInput"]["Value"]["attachmentsByRange"].values()
            self.assertEqual(ref["OutputUUID"], previous)
            self.assertTrue(step["WFReplaceTextRegularExpression"])
            self.assertTrue(step["WFReplaceTextCaseSensitive"])
            self.assertEqual(step["WFReplaceTextReplace"], "")
            previous = step["UUID"]
        self.assertEqual(params("appendvariable")[-1]["WFInput"]["Value"]["OutputUUID"], previous)

        def compact(record, indent):
            raw = json.dumps(record, ensure_ascii=False, indent=indent)
            for step in replacements:
                raw = re.sub(step["WFReplaceTextFind"], step["WFReplaceTextReplace"], raw)
            return json.loads(raw)

        for indent in [None, 2]:
            for bits in range(16):
                keys = ("date", "body", "sender", "conversation_id")
                row = {k: k if bits & (1 << i) else "" for i, k in enumerate(keys)}
                expected = {k: v for k, v in row.items() if v}
                self.assertEqual(compact(row, indent), expected)
            blank = {"author": {"display": "", "emails": ""}, "GUID": None,
                     "referencedMessage": {"date": "", "body": ""}}
            self.assertEqual(compact({"date": "", "properties": blank, "body": "ok"}, indent),
                             {"body": "ok"})
            recipients = json.dumps({"display": 'abc, "test":""', "emails": ""})
            body = '🍊 {\n"GUID":"","body":null} ' + recipients + ' \\'
            properties = {"GUID":"", "service":None, "isRead":False, "size":0, "subject":" ",
                          "author":{"display":"fixture","phones":"","emails":""},
                          "recipients":recipients,"referencedMessage":{"body":"","date":""},
                          "attachments":'{"name":"fixture.png","size":0}', "reaction":""}
            row = {"sender":"", "properties":properties, "body":body,"conversation_id":""}
            self.assertEqual(compact(row, indent), {"body":body, "properties":{
                "isRead":False, "size":0, "subject":" ", "author":{"display":"fixture"},
                "recipients":recipients, "attachments":properties["attachments"]}})
            row["body"] = ""
            self.assertEqual(compact(row, indent)["properties"]["attachments"], properties["attachments"])

    def test_escaped_pages_and_metadata_excerpts(self):
        matches = [a["WFWorkflowActionParameters"] for a in self.actions
                   if a["WFWorkflowActionIdentifier"].endswith(".text.match")]
        self.assertEqual(len(matches), 2)
        for match in matches:
            self.assertEqual(match["WFMatchTextPattern"], r"(?s)\A.{0,1024}")
        limit = next(a["WFWorkflowActionParameters"]["WFNumberValue"] for a in self.actions
                     if a["WFWorkflowActionIdentifier"].endswith(".conditional"))
        for ch in ('\\', '"', '\n', '\x01', '🍊'):
            body = ch * ((128 << 10) // len(ch.encode()))
            record = json.dumps({"body": body, "properties": "x" * (64 << 10)},ensure_ascii=False)
            envelope = json.dumps({"records": "\n".join([record]*limit)},ensure_ascii=False)
            self.assertLess(len(envelope.encode()), 8 << 20)

    def test_nullable_projection_and_ordered_pages(self):
        def params(name):
            return [(i,a["WFWorkflowActionParameters"]) for i,a in enumerate(self.actions)
                    if a["WFWorkflowActionIdentifier"].endswith("."+name)]

        (start,loop),*_,(end,_) = params("repeat.each")
        self.assertFalse(params("format.date"))
        _, record = params("dictionary")[-1]
        fields = record["WFItems"]["Value"]["WFDictionaryFieldValueItems"]
        date = next(f for f in fields if f["WFKey"]["Value"]["string"] == "date")
        ref, = date["WFValue"]["Value"]["attachmentsByRange"].values()
        self.assertEqual(ref["OutputUUID"], loop["UUID"])
        self.assertEqual(ref["OutputName"], "Repeat Item")
        prop, render = ref["Aggrandizements"]
        self.assertEqual(prop["PropertyName"], "date")
        self.assertEqual(render["Type"], "WFDateFormatVariableAggrandizement")
        self.assertEqual(render["WFDateFormatStyle"], "ISO 8601")
        self.assertTrue(render["WFISO8601IncludeTime"])
        self.assertEqual(params("conditional")[0][1]["WFNumberValue"], 4)
        (_,total),(i,size),(j,tail) = params("count")
        (_,get),(send,full),(finish,rest),(_,zero) = params("downloadurl")
        self.assertTrue(i < send < params("setvariable")[0][0] < end < j < finish)
        for post,count,position in [(full,size,loop),(rest,tail,total)]:
            items=post["WFJSONValues"]["Value"]["WFDictionaryFieldValueItems"]
            refs={x["WFKey"]["Value"]["string"]:next(iter(x["WFValue"]["Value"]["attachmentsByRange"].values())) for x in items}
            self.assertEqual(refs["total"]["OutputUUID"],total["UUID"])
            self.assertEqual(refs["end"]["OutputUUID"],position["UUID"])
            self.assertEqual(refs["count"]["OutputUUID"],count["UUID"])
        for _,combine in params("text.combine")[-2:]:
            self.assertEqual(combine["text"]["Value"],size["Input"]["Value"])
