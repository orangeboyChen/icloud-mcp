"""Check the unsigned artifact without access to Shortcuts or any private messages."""
import json
import plistlib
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
        self.assertEqual(properties, {"date", "body", "author", "conversation", "conversationGUID"})

    def test_find_and_wire_shape(self):
        by_name = [(a["WFWorkflowActionIdentifier"], a["WFWorkflowActionParameters"]) for a in self.actions]
        search, = [p for name,p in by_name if name.endswith(".MessageEntity")]
        self.assertEqual(search["AppIntentDescriptor"]["BundleIdentifier"],"com.apple.MobileSMS")
        self.assertFalse(search["WFContentItemLimitEnabled"])
        predicate, = search["WFContentItemFilter"]["Value"]["WFActionParameterFilterTemplates"]
        self.assertEqual((predicate["Property"],predicate["Operator"]),("date",1003))
        self.assertEqual(set(predicate["Values"]),{"Date","AnotherDate"})
        get, post = [p for name,p in by_name if name.endswith(".downloadurl")]
        self.assertEqual([get["WFHTTPMethod"],post["WFHTTPMethod"]],["GET","POST"])
        self.assertEqual(get["WFHTTPHeaders"],post["WFHTTPHeaders"])
        self.assertEqual(post["WFHTTPBodyType"],"JSON")
        self.assertEqual([p["WFControlFlowMode"] for name,p in by_name if name.endswith(".repeat.each")],[0,2])
        def keys(value):
            return {x["WFKey"]["Value"]["string"] for x in value["Value"]["WFDictionaryFieldValueItems"]}
        self.assertEqual(keys(post["WFJSONValues"]),{"count","records","window"})
        record, = [p for name,p in by_name if name.endswith(".dictionary") and "WFItems" in p]
        self.assertEqual(keys(record["WFItems"]),{"date","body","sender","conversation_id"})
        self.assertEqual(set(keys(record["WFItems"])),set(json.loads((ROOT/"shortcuts/example.json").read_text())["messages"][0]))

    def test_repeat_discards_textless_items_before_counting(self):
        actions = [(x["WFWorkflowActionIdentifier"].rsplit(".",1)[-1],
                    x["WFWorkflowActionParameters"]) for x in self.actions]
        def params(suffix):
            return [(i,a["WFWorkflowActionParameters"]) for i,a in enumerate(self.actions)
                    if a["WFWorkflowActionIdentifier"].endswith("."+suffix)]

        (start, loop), (end, results) = params("repeat.each")
        (check, guard), (alternate, otherwise), (last, close) = params("conditional")
        self.assertEqual([guard["WFControlFlowMode"],otherwise["WFControlFlowMode"],close["WFControlFlowMode"]],[0,1,2])
        self.assertEqual(guard["GroupingIdentifier"],close["GroupingIdentifier"])
        self.assertEqual(otherwise["GroupingIdentifier"],close["GroupingIdentifier"])
        self.assertEqual(guard["WFCondition"],100)
        self.assertTrue(start < check < alternate < last < end)
        self.assertEqual(actions[alternate+1][0],"nothing")
        self.assertEqual(alternate+2,last)
        ref=guard["WFInput"]["Variable"]["Value"]
        self.assertEqual(ref["OutputUUID"],actions[check-1][1]["UUID"])
        body_action=actions[check-1][1]["WFTextActionText"]
        body_ref,=body_action["Value"]["attachmentsByRange"].values()
        self.assertEqual(body_ref["OutputUUID"],loop["UUID"])
        self.assertEqual(body_ref["Aggrandizements"][0]["PropertyName"],"body")
        (record_index,_),=[pair for pair in params("dictionary") if "WFItems" in pair[1]]
        self.assertTrue(check<record_index<alternate)
        self.assertEqual(actions[alternate-1][0],"gettext")
        (counter,count),=params("count")
        (join,combine),=params("text.combine")
        self.assertTrue(end < counter < join)
        self.assertEqual(count["Input"]["Value"]["OutputUUID"],results["UUID"])
        self.assertEqual(combine["text"]["Value"]["OutputUUID"],results["UUID"])
        upload=params("downloadurl")[-1][1]["WFJSONValues"]["Value"]["WFDictionaryFieldValueItems"]
        refs={v["WFKey"]["Value"]["string"]:next(iter(v["WFValue"]["Value"]["attachmentsByRange"].values()))["OutputUUID"] for v in upload}
        self.assertEqual(refs["count"],count["UUID"])
        self.assertEqual(refs["records"],combine["UUID"])
