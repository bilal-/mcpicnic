# /// script
# dependencies = ["jsonschema>=4.23,<5"]
# ///
"""Validate the design examples and capability-contract regression cases."""

import json
import unittest
from copy import deepcopy
from pathlib import Path

from jsonschema import Draft202012Validator, FormatChecker, ValidationError


ROOT = Path(__file__).resolve().parent


def load(name):
    return json.loads((ROOT / name).read_text())


MANIFEST = Draft202012Validator(load("manifest.schema.json"), format_checker=FormatChecker())
TOOLS = load("tools.schema.json")
SHARED = {
    "list_threads": "messaging.read",
    "search_messages": "messaging.read",
    "read_thread": "messaging.read",
    "send_message": "messaging.send",
}


def check_manifest(manifest):
    """Check schema and local cross-references. Registration also checks installed handlers."""
    MANIFEST.validate(manifest)
    if manifest["kind"] not in {"inbox", "app"}:
        return
    declared = set(manifest["capabilities"])
    for capability in declared:
        namespace = capability.partition(".")[0]
        if capability in SHARED.values():
            continue
        if namespace == "messaging" or namespace != manifest["id"]:
            raise ValueError(f"Unregistered namespace or shared capability: {capability}")
    feature_ids = set()
    for feature in manifest.get("coverage", []):
        if feature["id"] in feature_ids or set(feature["operations"]) - manifest["operations"].keys():
            raise ValueError(f"Duplicate feature or unknown operation: {feature['id']}")
        feature_ids.add(feature["id"])
    for operation, requirements in manifest["operations"].items():
        if operation == "list_inboxes":
            raise ValueError("The hub owns list_inboxes")
        if set(requirements) - declared:
            raise ValueError(f"Undeclared capability for {operation}")
        if operation in SHARED and SHARED[operation] not in requirements:
            raise ValueError(f"Missing required shared capability for {operation}")


class CapabilityContract(unittest.TestCase):
    def test_examples_and_schemas(self):
        for path in ROOT.glob("*.schema.json"):
            Draft202012Validator.check_schema(load(path))
        for path in (ROOT / "examples").glob("*.json"):
            check_manifest(load(path))

    def test_new_product_action_does_not_expand_old_grant(self):
        manifest = load("examples/whatsapp.json")
        existing_grant = frozenset(manifest["capabilities"])
        manifest["capabilities"]["whatsapp.react"] = {
            "label": "React",
            "description": "React to a message in this inbox.",
        }
        manifest["operations"]["whatsapp_react"] = ["whatsapp.react"]
        check_manifest(manifest)
        requirements = set(manifest["operations"]["whatsapp_react"])
        self.assertFalse(requirements <= existing_grant)
        self.assertTrue(requirements <= existing_grant.union({"whatsapp.react"}))

    def test_unknown_or_underprotected_operations(self):
        base = load("examples/whatsapp.json")
        for requirement in ["messaging.read", "unknown.action", "whatsapp.*"]:
            manifest = deepcopy(base)
            manifest["operations"]["send_message"] = [requirement]
            with self.subTest(requirement=requirement), self.assertRaises((ValidationError, ValueError)):
                check_manifest(manifest)
        base["capabilities"]["calendar.cancel_event"] = {"label": "Cancel", "description": "Cancel events."}
        with self.assertRaises(ValueError):
            check_manifest(base)

    def test_whatsapp_directories_and_receipts_are_independent_of_message_access(self):
        whatsapp = load("examples/whatsapp.json")
        assistant = load("examples/claude.json")
        expected = {
            "whatsapp_list_groups": "whatsapp.groups_read",
            "whatsapp_list_communities": "whatsapp.communities_read",
            "whatsapp_list_contacts": "whatsapp.contacts_read",
            "get_message_receipt": "whatsapp.receipts_read",
            "whatsapp_list_status_activity": "whatsapp.status_activity_read",
            "whatsapp_list_observed_pins": "whatsapp.pins_read",
            "whatsapp_get_chat_settings": "whatsapp.chat_settings_read",
        }
        for name, required in expected.items():
            with self.subTest(operation=name):
                self.assertEqual(whatsapp["operations"][name], [required])
                self.assertIn(name, assistant["operations"])
                self.assertIn(name + "_input", TOOLS["$defs"])
                self.assertIn(name + "_output", TOOLS["$defs"])
        receipt = Draft202012Validator({**TOOLS, "$ref": "#/$defs/get_message_receipt_output"}, format_checker=FormatChecker())
        receipt.validate({"state": "unknown", "audience": "unknown", "coverage": "partial"})
        receipt.validate({"state": "read", "audience": "group", "coverage": "partial",
                          "recipient_scope": "at_least_one", "watching_since": "2026-11-30T06:00:00Z"})
        with self.assertRaises(ValidationError):
            receipt.validate({"state": "read", "audience": "group", "coverage": "partial", "recipient_scope": "all"})
        with self.assertRaises(ValidationError):
            receipt.validate({"state": "unread", "audience": "group", "coverage": "partial"})

    def test_feature_coverage_references_are_consistent_and_optional(self):
        manifest = load("examples/whatsapp.json")
        feature = manifest["coverage"][0]
        base = {key: value for key, value in manifest.items() if key != "coverage"}
        check_manifest(base)
        for invalid in [
            [feature, feature],
            [{**feature, "operations": ["missing_tool"]}],
            [{**feature, "operations": []}],
            [{**feature, "support": "unavailable"}],
        ]:
            with self.subTest(invalid=invalid), self.assertRaises((ValidationError, ValueError)):
                check_manifest({**base, "coverage": invalid})
        check_manifest({**base, "coverage": [{**feature, "support": "unavailable", "operations": []}]})

    def test_discovery_uses_ids(self):
        permissions = Draft202012Validator({**TOOLS, "$ref": "#/$defs/Permissions"})
        permissions.validate(["messaging.read", "whatsapp.react"])
        for invalid in [["Read"], ["write"], ["whatsapp.*"], ["whatsapp.react", "whatsapp.react"]]:
            with self.subTest(invalid=invalid), self.assertRaises(ValidationError):
                permissions.validate(invalid)


if __name__ == "__main__":
    unittest.main()
