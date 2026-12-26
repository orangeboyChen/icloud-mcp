"""Check the unsigned artifact without access to Shortcuts or any private messages."""
import hashlib
import json
import plistlib
import re
import subprocess
import sys
import tempfile
import unittest
from datetime import datetime, timedelta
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
                                      "conversationGUID", "conversationName", "service", "transferGUID"})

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
        self.assertEqual(keys(record["WFItems"]), {"date", "body", "sender", "properties"})

    def test_control_flow_enters_upload_only_in_final_scan(self):
        stack = []
        for a in self.actions:
            name = a["WFWorkflowActionIdentifier"].split("actions.")[-1]
            args = a["WFWorkflowActionParameters"]
            mode = args.get("WFControlFlowMode")
            if mode == 0:
                stack.append((name, args["GroupingIdentifier"]))
            elif mode == 1:
                self.assertEqual(stack[-1], ("conditional", args["GroupingIdentifier"]))
            elif mode == 2:
                self.assertEqual(stack.pop(), (name, args["GroupingIdentifier"]))
            if name == "downloadurl" and args["WFHTTPMethod"] == "POST":
                self.assertEqual(stack[0][0], "repeat.count")
                self.assertGreater(len(stack), 2)
        self.assertFalse(stack)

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
        for label in ("【】", "【 】", "text【Fixture】", "\n【Fixture】", "[Fixture]", " 【Fixture】"):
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
        self.assertEqual(reports, ["Retrieved: 6\nSearches: 1\nSpan (s): 86400\nCompleted ranges: 1\nLast step limit (ms): 86400000\nLast result: 6\nChat ID: 1\nOutside number format: 1\n"
                                   "Multiple recipients: 1\nNot on allowed list: 1\n"
                                   "Missing or conflicting metadata: 1\nTextless without stable ID: 0\nAccepted: 1\nLast page: count=1 end=1 total=1\nReceipt: committed\nInserted: 1"])
        self.assertEqual(posts, simulate(self.actions, rows, "OFF"))
        self.assertEqual(posts[0]["total"], "1")
        reports.clear()
        simulate(self.actions, [], "OFF", reports)
        self.assertIn("Accepted: 0", reports[0])
        self.assertIn("Receipt: committed", reports[0])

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
        self.assertIn("Stage: result cap at minimum step", reports[0])
        self.assertIn("Step limit (ms): 500", reports[0])
        self.assertIn("Last result: 500", reports[0])
        self.assertNotIn("fixture", reports[0])

    def test_elapsed_seconds_cannot_clamp_or_stall_the_scan(self):
        from copy import deepcopy

        graph = deepcopy(self.actions)
        for node in graph:
            p = node["WFWorkflowActionParameters"]
            if p.get("WFTimeUntilUnit") == "Seconds":
                node["WFWorkflowActionIdentifier"] = "is.workflow.actions.number"
                node["WFWorkflowActionParameters"] = {"UUID": p["UUID"], "WFNumberActionNumber": 0}
        reports, queries = [], []
        posts = simulate(graph, [], "OFF", reports, start="1970-01-01T00:00:00Z", searches=queries)
        self.assertEqual(len(queries), 7)
        self.assertEqual(len(set(queries)), 7)
        self.assertEqual(len(posts), 1)
        self.assertEqual(posts[0]["count"], "0")
        self.assertIn("Searches: 7", reports[0])

    def test_collapsed_native_ticks_cannot_commit_a_week(self):
        from copy import deepcopy
        graph = deepcopy(self.actions)
        for node in graph:
            params = node["WFWorkflowActionParameters"]
            if params.get("WFTimeUntilUnit") == "Total Time":
                node["WFWorkflowActionIdentifier"] = "is.workflow.actions.number"
                node["WFWorkflowActionParameters"] = {"UUID": params["UUID"], "WFNumberActionNumber": 0}
        reports, queries = [], []
        posts = simulate(graph, [], "OFF", reports, start="1970-01-01T00:00:00Z", searches=queries)
        self.assertEqual((queries, posts), ([], []))
        self.assertIn("cursor and remaining span disagree", reports[0])
        self.assertIn("Searches: 0", reports[0])

    def test_premature_final_branch_blocks_even_empty_receipts(self):
        from copy import deepcopy
        graph = deepcopy(self.actions)
        for node in graph:
            params = node["WFWorkflowActionParameters"]
            if params.get("WFCondition") == 2 and params.get("WFNumberValue") == 0:
                params["WFNumberValue"] = 10**15
        reports, queries = [], []
        posts = simulate(graph, [], "OFF", reports, start="1970-01-01T00:00:00Z", searches=queries)
        self.assertEqual(posts, [])
        self.assertEqual(len(queries), 1)
        self.assertIn("fewer than seven completed ranges", reports[0])

    def test_empty_first_sync_has_a_finite_cursor(self):
        for suffix, expected in (("Z", 7), (".000001Z", 8), (".999999Z", 8)):
            reports, queries = [], []
            posts = simulate(self.actions, [], "OFF", reports, start="1970-01-01T00:00:00Z",
                             until="2026-01-02T00:00:00" + suffix, searches=queries)
            self.assertEqual(len(queries), expected)
            self.assertEqual(len(set(queries)), expected)
            self.assertEqual(posts, [{"count": "0", "records": "", "window": "fixture"}])
            self.assertIn(f"Searches: {expected}\nSpan (s): 604800", reports[0])
            self.assertNotIn("Incomplete", reports[0])

    def test_lost_cursor_stops_before_another_query(self):
        from copy import deepcopy
        graph = deepcopy(self.actions)
        for node in graph:
            args = node["WFWorkflowActionParameters"]
            if args.get("WFVariableName") == "Lower" and "Upper" in str(args.get("WFInput", {})):
                args["WFVariableName"] = "Unused"
        reports, queries = [], []
        posts = simulate(graph, [], "OFF", reports, start="1970-01-01T00:00:00Z", searches=queries)
        self.assertEqual(posts, [])
        self.assertEqual(len(queries), 1)
        self.assertIn("cursor and remaining span disagree", reports[0])

    def test_no_repeated_search_for_stationary_day(self):
        from copy import deepcopy
        graph = deepcopy(self.actions)
        for node in graph:
            p = node["WFWorkflowActionParameters"]
            if p.get("WFNumberActionNumber") == 86400000:
                p["WFNumberActionNumber"] = 0
        reports, queries = [], []
        self.assertEqual(simulate(graph, [], "OFF", reports, start="1970-01-01T00:00:00Z", searches=queries), [])
        self.assertEqual(queries, [])
        self.assertIn("Stage: date did not advance by step", reports[0])
        self.assertIn("Completed ranges: 0", reports[0])

    def test_calendar_rollovers(self):
        for end in ("2027-01-01", "2024-03-05", "2026-03-07", "2026-05-01", "2100-03-01"):
            queries = []
            until = end + "T07:58:00Z"
            posts = simulate(self.actions, [], "OFF", [], start="1970-01-01T00:00:00Z", until=until, searches=queries)
            self.assertEqual(len(posts), 1)
            self.assertEqual(len(queries), 7)
            self.assertEqual(datetime.fromisoformat(queries[0][0]), datetime.fromisoformat(until) - timedelta(days=7))
            self.assertEqual(queries[-1][1], until)

    def test_seven_day_bootstrap_and_incremental_windows(self):
        rows = [dict(fixture("78901", str(i)), date=date) for i, date in enumerate((
            "2025-10-01T00:00:00Z", "2025-12-25T12:29:59Z", "2025-12-25T12:30:00Z",
            "2026-01-01T12:30:00Z", "2026-01-01T12:30:01Z"))]
        until = rows[3]["date"]
        for start, first in (("1970-01-01T00:00:00Z", 2), (rows[0]["date"], 0), (until, 3)):
            queries = []
            posts = simulate(self.actions, rows, "OFF", start=start, until=until, searches=queries)
            self.assertEqual(queries[0][0], rows[first]["date"])
            self.assertEqual(queries[-1][1], until)
            self.assertTrue(all(u == v for (_, u), (v, _) in zip(queries, queries[1:])))
            self.assertEqual([json.loads(line)["body"] for line in posts[0]["records"].splitlines()],
                             [str(n) for n in range(first, 4)])
            self.assertEqual(posts[0]["window"], "fixture")

    def test_signed_fractional_bounds(self):
        for suffix in ("5", "50", "500000", "500001", "000001", "999999"):
            first = 500000 if suffix in ("5", "50") else int(suffix)
            start = "2026-01-01T12:00:00." + suffix + "Z"
            until = "2026-01-01T12:00:01.250001Z"
            base = datetime.fromisoformat("2026-01-01T12:00:00Z")
            times = [base + timedelta(microseconds=n) for n in (first - 1, first, first + 1, 1250000, 1250001, 1250002)]
            rows = [dict(fixture("78901", str(i)), date=t.isoformat()) for i,t in enumerate(times)]
            posts = simulate(self.actions, rows, "OFF", start=start, until=until)
            got = [json.loads(line) for page in posts for line in page["records"].splitlines()]
            self.assertEqual([r["body"] for r in got], ["1", "2", "3", "4"])
            self.assertEqual([datetime.fromisoformat(r["date"]) for r in got], times[1:5])
            self.assertEqual(posts[0]["total"], "4")

    def test_first_sync_does_not_call_the_incremental_order_check(self):
        actions = [(a["WFWorkflowActionIdentifier"], a["WFWorkflowActionParameters"]) for a in self.actions]
        bootstrap, = [p for _, p in actions if p.get("WFConditionalActionString") == "1970-01-01T00:00:00Z"]
        self.assertEqual(bootstrap["WFCondition"], 4)
        until = "2026-01-02T00:00:00.500001Z"
        base = datetime.fromisoformat(until) - timedelta(days=7)
        data = [dict(fixture("78901", str(i)), date=t.isoformat()) for i, t in enumerate(
            (base - timedelta(microseconds=1), base, datetime.fromisoformat(until),
             datetime.fromisoformat(until) + timedelta(microseconds=1)))]
        reports = []
        posts = simulate(self.actions, data, "OFF", reports, start="1970-01-01T00:00:00Z", until=until)
        self.assertIn("Span (s): 604800", reports[0])
        self.assertEqual([json.loads(row)["body"] for row in posts[0]["records"].splitlines()], ["1", "2"])

    def test_equal_and_reversed_subsecond_checkpoints(self):
        instant = "2026-01-01T12:00:00.500000Z"
        rows = [dict(fixture("78901", "same-tick"), date=instant)]
        page, = simulate(self.actions, rows, "OFF", start=instant, until=instant)
        self.assertEqual(page["count"], "1")
        self.assertEqual(datetime.fromisoformat(json.loads(page["records"])["date"]), datetime.fromisoformat(instant))
        reports, queries = [], []
        self.assertEqual(simulate(self.actions, rows, "OFF", reports, start=instant,
                                  until="2026-01-01T12:00:00.499999Z", searches=queries), [])
        self.assertFalse(queries)
        self.assertIn("Stage: reversed window", reports[0])

    def test_half_open_windows_and_offsets(self):
        lower = "2026-01-01T00:00:00Z"
        upper = "2026-01-03T00:00:00.654321Z"
        instants = ["2025-12-31T23:59:59.999Z", lower, "2026-01-01T23:59:59.999Z",
                    "2026-01-02T00:00:00Z", "2026-01-02T08:00:00+08:00",
                    "2026-01-02T00:00:00.001Z", "2026-01-03T00:00:00Z",
                    "2026-01-03T00:00:01Z"]
        data = [dict(fixture("78901", str(i)), date=t) for i, t in enumerate(instants)]
        ranges = []
        posts = simulate(self.actions, data, "OFF", start=lower, until=upper, searches=ranges)
        self.assertEqual(ranges, [(lower, instants[3]), (instants[3], instants[6]), (instants[6], instants[7])])
        self.assertEqual([json.loads(line)["body"] for post in posts for line in post["records"].splitlines()],
                         ["1", "2", "3", "4", "5", "6"])

    def test_partial_scans_never_acknowledge(self):
        first = fixture("78901", "synthetic-private")
        poison = dict(first, date="2026-01-02T00:00:01Z")
        for data, stage, options in (
            ([first] + [poison] * 500, "result cap at minimum step", {"until": "2026-01-02T00:00:02Z"}),
            ([dict(first, date="")], "missing message date", {}),
            ([], "reversed window", {"start": "2026-01-03T00:00:00Z"}),
            ([], "search budget", {"start": "2021-01-01T00:00:00Z"}),
        ):
            reports = []
            self.assertEqual(simulate(self.actions, data, "OFF", reports, **options), [])
            self.assertIn("Stage: " + stage, reports[0])
            self.assertIn("Searches:", reports[0])
            self.assertNotIn("synthetic-private", reports[0])
            self.assertNotIn("2026-", reports[0])

    def test_native_date_shapes_and_ascii_counters(self):
        params = [(a["WFWorkflowActionIdentifier"].split(".")[-1], a["WFWorkflowActionParameters"])
                  for a in self.actions]
        self.assertFalse(any(kind == "getitemfromlist" for kind, _ in params))
        self.assertFalse(any("Custom" == ref.get("WFDateFormatStyle") for ref in children(self.template)
                             if isinstance(ref, dict)))
        self.assertFalse(any("\u0e50" <= ch <= "\u0e59" for ch in str(self.template)))
        for kind, p in params:
            if kind == "adjustdate":
                self.assertEqual(p["WFAdjustOperation"], "Add")
                self.assertEqual(p["WFDuration"]["Value"]["Magnitude"]["Type"], "ActionOutput")
            if kind == "gettimebetweendates":
                self.assertIn(p["WFTimeUntilUnit"], ("Seconds", "Total Time"))
                for name in ("WFTimeUntilFromDate", "WFInput"):
                    self.assertEqual(p[name]["WFSerializationType"], "WFTextTokenString")

    def test_duration_precision_loss_stops_the_scan(self):
        from copy import deepcopy
        actions = deepcopy(self.actions)
        for node in actions:
            params = node["WFWorkflowActionParameters"]
            stamp = params.get("WFDateActionDate", {})
            if "WFPreprocessedDate" in stamp:
                stamp["WFPreprocessedDate"] = datetime(1970, 1, 1)
        data = [dict(fixture("78901", str(i)), date=f"2026-01-01T00:00:0{i//300}Z") for i in range(600)]
        reports = []
        self.assertEqual(simulate(actions, data, "OFF", reports), [])
        self.assertIn("Stage: date did not advance", reports[0])
        self.assertIn("Searches: 4", reports[0])

    def test_dense_consecutive_seconds(self):
        rows = [dict(fixture("78901", str(i)), date=f"2026-01-01T00:00:0{i//300}Z") for i in range(600)]
        queries = []
        posts = simulate(self.actions, rows, "OFF", until="2026-01-03T00:00:00Z", searches=queries)
        self.assertEqual(queries[5][0], queries[4][1])
        self.assertEqual(datetime.fromisoformat(queries[5][1]), datetime.fromisoformat("2026-01-01T00:00:01Z"))
        self.assertEqual(queries[-1][1], "2026-01-03T00:00:00Z")
        self.assertEqual(len(posts), 150)
        bodies = [json.loads(line)["body"] for post in posts for line in post["records"].splitlines()]
        self.assertEqual(bodies, [str(i) for i in range(600)])

    def test_locale_and_filtered_cursor(self):
        # Four records parse before the server checks the two page bounds.
        rows = [fixture("78901", str(i)) for i in range(1002)]
        for i, row in enumerate(rows):
            row["date"] = f"2026-01-01T00:{i//60:02}:{i%60:02}Z"
        reports = []
        posts = simulate(self.actions, rows, "OFF", reports, grouping="\u202f")
        self.assertEqual(len(posts), 251)
        self.assertEqual(receipt([dict(posts[0], total="1,002")]), "invalid batch: page_bounds")
        self.assertEqual(receipt([dict(posts[0], end="1")]), "invalid batch: page_bounds")
        self.assertEqual(receipt([posts[-1]]), "invalid batch: page_sequence")
        for i, page in enumerate(posts):
            self.assertEqual((page["count"], page["end"], page["total"]),
                             ("2" if i == 250 else "4", str(min((i+1)*4, 1002)), "1002"))
        self.assertIn("count=2 end=1002 total=1002", reports[0])
        self.assertIn("Receipt: committed", reports[0])

    def test_non_ascii_counters_stop_before_upload(self):
        rows = [fixture("78901", str(i)) for i in range(11)]
        reports = []
        self.assertEqual(simulate(self.actions, rows, "OFF", reports, digits="abcdefghij"), [])
        self.assertIn("invalid number", reports[0])

    def test_inserted_and_batch_diagnostics(self):
        rows = [fixture("78901", str(i)) for i in range(5)]
        for data in (rows, []):
            reports = []
            def respond(sent):
                ack = receipt(sent)
                if not ack.get("pending"):
                    ack.update(inserted=0, batch_id=42)
                return ack
            posts = simulate(self.actions, data, "OFF", reports, reply=respond)
            self.assertEqual(len(posts), 2 if data else 1)
            self.assertIn("Receipt: committed\nInserted: 0\nBatch ID: 42", reports[0])
            self.assertNotIn("fixture", reports[0])

    def test_rejected_receipt_stops_posts(self):
        rows = [fixture("78901", "private fixture") for _ in range(14)]
        for bad in ({"parsed": 4, "inserted": 0, "pending": True, "error": 1},
                    "invalid batch: page_bounds", "invalid batch: page_sequence", "private fixture",
                    {}, {"parsed": 4, "inserted": 1}, {"parsed": 3, "inserted": 0, "pending": True}):
            reports = []
            posts = simulate(self.actions, rows, "OFF", reports,
                             reply=lambda sent: receipt(sent) if len(sent) == 1 else bad)
            self.assertEqual(len(posts), 2)
            self.assertIn("count=4 end=8 total=14", reports[0])
            self.assertIn("rejected", reports[0])
            self.assertNotIn("private fixture", reports[0])

    def test_legacy_identity_projections(self):
        guid = "SMS;-;78901"
        row = fixture("78901", "fixture", guid=guid, service="SMS")
        row["author"]["text"] = "78901"
        def record():
            return json.loads(simulate(self.actions, [row], "OFF")[0]["records"])
        result = record()
        self.assertEqual(result["sender"], "78901")
        self.assertEqual(result["properties"]["conversation"]["conversationGUID"], guid)
        self.assertEqual(result["properties"]["service"], "SMS")
        row["author"]["text"] = "Private label"
        self.assertEqual(record()["sender"], "")
        row["author"]["person"]["Phone Numbers"] = ""
        row["author"]["text"] = "78901"
        self.assertEqual(record()["sender"], "")

    def test_transfer_only_fallback(self):
        timestamp = "2026-01-01T00:00:01Z"
        transfers = [f"00000000-0000-4000-8000-{i:012x}" for i in (1, 2)]
        rows = [dict(fixture("78901", ""), date=timestamp, transferGUID=key,
                     attachments=[{"name": "synthetic.bin", "url": "https://fixture.invalid/",
                                   "size": 42, "bytes": "private bytes"}]) for key in transfers]

        def export(items):
            posts = simulate(self.actions, items, "OFF")
            self.assertEqual(posts[0]["count"], "2")
            return [json.loads(line) for line in posts[0]["records"].splitlines()]

        first = export(rows)
        # This is the only differing field that reaches mediaIdentity. The Go
        # decoder consumes a JSON object stream in the attachments string.
        keys = set()
        for record, transfer in zip(first, transfers):
            self.assertEqual(record["body"], "")
            self.assertEqual(datetime.fromisoformat(record["date"]), datetime.fromisoformat(timestamp))
            digest = hashlib.sha256(("messages-transfer-v1:" + transfer).encode()).hexdigest()
            self.assertEqual(json.loads(record["properties"]["attachments"]), {"sha256": digest})
            keys.add(record["properties"].pop("attachments"))
            for private in (transfer, "synthetic.bin", "fixture.invalid", "private bytes"):
                self.assertNotIn(private, json.dumps(record))
        self.assertEqual(len(keys), 2)
        self.assertEqual(first[0], first[1])
        retry = export([dict(row, attachments=[], isRead=True) for row in reversed(rows)])
        self.assertEqual({r["properties"]["attachments"] for r in retry}, keys)

    def test_unknown_transfer_is_skipped_and_counted(self):
        uid = "00000000-0000-4000-8000-000000000001"
        base = dict(fixture("78901", ""), date="2026-01-01T00:00:01Z")
        unknown = [dict(base, transferGUID=token) for token in (
            "", "unavailable", "private.bin", "00000000-0000-0000-0000-000000000000", uid + "\n" + uid)]
        unknown.extend([dict(base, attachments=[{"size": 10}])])
        reports = []
        posts = simulate(self.actions, unknown, "OFF", reports)
        self.assertEqual(posts, [{"count": "0", "records": "", "window": "fixture"}])
        self.assertIn(f"Textless without stable ID: {len(unknown)}\n", reports[0])
        self.assertNotIn(uid, reports[0])
        native = [dict(base, GUID=uid), dict(base, url="sms://open?message-guid=" + uid)]
        rows = [dict(base, transferGUID="at_0_" + uid), *unknown, *native, dict(base, body="plain")]
        post, = simulate(self.actions, rows, "OFF")
        self.assertEqual(post["count"], "4")
        records = [json.loads(line) for line in post["records"].splitlines()]
        self.assertTrue(records[0]["properties"]["attachments"])
        self.assertEqual([r["properties"]["attachments"] for r in records[1:]], [""] * 3)

    def test_transfer_is_evaluated_only_after_local_gates(self):
        class Forbidden(dict):
            def get(self, key, default=None):
                if key == "transferGUID":
                    raise AssertionError("unexpected media projection")
                return super().get(key, default)

        rows = [fixture("chat12345", ""), fixture("13100000000", ""), fixture("123", ""),
                fixture("78901", "", recipients=[1, 2]), fixture("78901", "", phone="99999"),
                fixture("78901", "plain"), dict(fixture("78901", ""), GUID="00000000-0000-4000-8000-000000000002")]
        post, = simulate(self.actions, list(map(Forbidden, rows)), "OFF")
        self.assertEqual(post["count"], "2")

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
                    self.assertEqual(row["properties"], {"datePrecision": "microseconds",
                                                         "conversationURL": "sms://open?groupid=78901",
                                                         "conversation": {"conversationGUID": ""}, "service": "",
                                                         "GUID": "", "messageURL": "", "attachments": ""})


def fixture(handle, body, *, phone=None, display=None, recipients=None, name="", guid="", service=""):
    return {"date": "2026-01-01T12:30:00Z", "body": body, "service": service,
            "author": {"person": {"Phone Numbers": handle if phone is None else phone}},
            "conversation": {"url": "sms://open?groupid=" + handle, "conversationGUID": guid,
                             "recipients": [1] if recipients is None else recipients,
                             "conversationName": name, "displayName": handle if display is None else display}}


def receipt(posts):
    """Synthetic sink mirroring count, bounds, sequence and cumulative final parsing."""
    page = posts[-1]
    size = len([row for row in page["records"].splitlines() if row])
    if page["count"] != str(size):
        return "invalid batch: count_mismatch"
    if "end" not in page and "total" not in page:
        return {"parsed": size, "inserted": size}
    if not all(re.fullmatch("[0-9]+", page[k]) for k in ("end", "total")):
        return "invalid batch: page_bounds"
    end, total = int(page["end"]), int(page["total"])
    if not size or end < size or end > total:
        return "invalid batch: page_bounds"
    previous = posts[-2] if len(posts) > 1 else {"end": "0", "total": str(total)}
    if int(previous["end"]) != end - size or int(previous["total"]) != total:
        return "invalid batch: page_sequence"
    if end < total:
        return {"parsed": size, "inserted": 0, "pending": True}
    return {"parsed": total, "inserted": total}


def simulate(actions, messages, listed, reports=None, *, start="2026-01-01T00:00:00Z",
             until="2026-01-02T00:00:00Z", reply=None, grouping="", searches=None, digits="0123456789"):
    """Exercise the emitted graph with synthetic projections and in-memory HTTP sinks."""
    outputs, variables, posts = {}, {}, []
    graph = [(a["WFWorkflowActionIdentifier"].split("actions.")[-1], a["WFWorkflowActionParameters"])
             for a in actions]
    ends = {p["GroupingIdentifier"]: i for i, (_, p) in enumerate(graph) if p.get("WFControlFlowMode") == 2}

    alternatives = {p["GroupingIdentifier"]: i for i, (_, p) in enumerate(graph) if p.get("WFControlFlowMode") == 1}

    def resolve(ref):
        if ref["Type"] == "Variable":
            value = variables[ref["VariableName"]]
        else:
            value = outputs[ref["OutputUUID"]]
        if ref.get("OutputName") == "Repeat Index":
            return value[0]
        if ref.get("OutputName") == "Repeat Item":
            value = value[1]
        for prop in ref.get("Aggrandizements", []):
            if "PropertyName" in prop:
                value = value.get(prop["PropertyName"], "") if value else ""
            elif prop.get("CoercionItemClass") == "WFURLContentItem":
                value = value.get("url", "")
            elif prop.get("CoercionItemClass") == "WFStringContentItem" and isinstance(value, dict):
                value = value.get("text", "")
            elif prop.get("WFDateFormatStyle") == "ISO 8601" and value:
                value = datetime.fromisoformat(value).isoformat(timespec="seconds").replace("+00:00", "Z")
            elif prop.get("WFDateFormatStyle") == "Custom" and value:
                value = datetime.fromisoformat(value).isoformat(timespec="milliseconds").replace("+00:00", "Z")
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
            if (grouping or digits != "0123456789") and ref.get("OutputName") == "Count":
                value = f"{value:,}".replace(",", grouping).translate(str.maketrans("0123456789", digits))
            result = result.replace("\ufffc", str(value), 1)
        return result

    class StopShortcut(Exception):
        pass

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
                    right = p.get("WFNumberValue", p.get("WFConditionalActionString"))
                    if {4: left == right, 2: left > right}[p["WFCondition"]]:
                        run(i + 1, alternatives.get(p["GroupingIdentifier"], end))
                    elif p["GroupingIdentifier"] in alternatives:
                        run(alternatives[p["GroupingIdentifier"]] + 1, end)
                i = end
            elif kind.endswith(".MessageEntity"):
                predicate, = p["WFContentItemFilter"]["Value"]["WFActionParameterFilterTemplates"]
                lower = render(predicate["Values"]["Date"])
                upper = render(predicate["Values"]["AnotherDate"])
                if searches is not None:
                    searches.append((lower, upper))
                lo, hi = map(datetime.fromisoformat, (lower, upper))
                value = [row for row in messages if lo <= datetime.fromisoformat(row.get("date") or start) <= hi][:500]
            elif kind == "adjustdate":
                base = datetime.fromisoformat(render(p["WFDate"]))
                offset = resolve(p["WFDuration"]["Value"]["Magnitude"])
                value = (base + timedelta(seconds=int(offset))).isoformat().replace("+00:00", "Z")
            elif kind == "gettimebetweendates":
                before = datetime.fromisoformat(render(p["WFTimeUntilFromDate"]))
                after = datetime.fromisoformat(render(p["WFInput"]))
                interval = (after - before).total_seconds()
                value = int(interval) if p["WFTimeUntilUnit"] == "Seconds" else interval
            elif kind == "math":
                operation = p["WFMathOperation"]
                lhs = render(p["WFInput"])
                rhs = p["WFScientificMathOperand"] if operation == "…" else p["WFMathOperand"]
                if isinstance(rhs, dict):
                    rhs = render(rhs)
                if operation == "…":
                    assert p["WFScientificMathOperation"] == "Modulus"
                    value = lhs % rhs
                else:
                    value = {"+": lhs + rhs, "-": lhs - rhs, "×": lhs * rhs}[operation]
            elif kind == "round":
                value = round(render(p["WFInput"]))
            elif kind == "exit":
                raise StopShortcut
            elif kind == "number":
                value = p["WFNumberActionNumber"]
                if isinstance(value, dict):
                    parsed = render(value)
                    value = int(parsed) if isinstance(parsed, str) else parsed
            elif kind == "date":
                date = p["WFDateActionDate"]
                if "WFPreprocessedDate" in date:
                    value = date["WFPreprocessedDate"].isoformat(timespec="milliseconds") + "Z"
                else:
                    value = render(date)
            elif kind == "gettext":
                value = listed if i == 3 else render(p["WFTextActionText"])
                if i == 4 and reports is not None:
                    value = "ON"
            elif kind == "showresult":
                reports.append(render(p["Text"]))
            elif kind == "text.match":
                pattern = p["WFMatchTextPattern"].replace(r"\z", r"\Z")
                value = [m[0] for m in re.finditer(pattern, render(p["text"]))]
            elif kind == "text.replace":
                repl = p["WFReplaceTextReplace"]
                if isinstance(repl, dict):
                    repl = render(repl)
                replacement = re.sub(r"\$(\d)", r"\\g<\1>", repl)
                value = re.sub(p["WFReplaceTextFind"].replace(r"\z", r"\Z"), replacement, render(p["WFInput"]))
            elif kind == "hash":
                projection = render(p["WFInput"])
                assert p["WFHashType"] == "SHA256"
                value = hashlib.sha256(projection.encode()).hexdigest()
            elif kind == "count":
                sequence = render(p["Input"])
                value = len(sequence) if isinstance(sequence, list) else int(bool(sequence))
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
                    post = render(p["WFJSONValues"])
                    posts.append(post)
                    value = reply(posts) if reply else receipt(posts)

                else:
                    value = {"window": "fixture", "from": start, "until": until}
            elif kind == "detect.dictionary":
                value = render(p["WFInput"])
            elif kind not in ("comment", "nothing", "date"):
                raise AssertionError(kind)
            outputs[uid] = value
            i += 1

    try:
        run(0, len(graph))
    except StopShortcut:
        pass
    return posts
