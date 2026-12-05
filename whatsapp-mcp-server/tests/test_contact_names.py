"""Synthetic stores only; never open the deployment's databases."""
import hashlib
from pathlib import Path
import sqlite3
import sys
import tempfile
import unittest
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))
import whatsapp


OWNER = "7000:1@s.whatsapp.net"
PHONE = "12340001@s.whatsapp.net"
LID = "90000001@lid"
TIME = "2026-01-01T12:00:00"


class ContactNameTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.messages = Path(self.temp.name) / "messages.db"
        self.contacts = Path(self.temp.name) / "whatsapp.db"
        self.patch = patch.object(whatsapp, "MESSAGES_DB_PATH", str(self.messages))
        self.patch.start()
        self.addCleanup(self.patch.stop)
        with sqlite3.connect(self.messages) as db:
            db.executescript("""
                CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TEXT);
                CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT,
                    timestamp TEXT, is_from_me INTEGER, media_type TEXT);
            """)
        self.make_contacts()

    def make_contacts(self, fields="first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT"):
        with sqlite3.connect(self.contacts) as db:
            db.executescript(f"""
                CREATE TABLE whatsmeow_device (jid TEXT PRIMARY KEY);
                CREATE TABLE whatsmeow_contacts (our_jid TEXT, their_jid TEXT, {fields},
                    PRIMARY KEY (our_jid, their_jid));
                CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE NOT NULL);
            """)
            db.execute("INSERT INTO whatsmeow_device VALUES (?)", (OWNER,))

    def add_chat(self, jid, name, time=TIME, message=True):
        with sqlite3.connect(self.messages) as db:
            db.execute("INSERT INTO chats VALUES (?, ?, ?)", (jid, name, time))
            if message:
                db.execute("INSERT INTO messages VALUES (?, ?, ?, ?, ?, 0, NULL)",
                           (jid, jid, jid.split("@")[0], "Synthetic message", time))

    def add_contact(self, jid, full="", first="", push="", business="", owner=OWNER):
        with sqlite3.connect(self.contacts) as db:
            db.execute("INSERT INTO whatsmeow_contacts VALUES (?, ?, ?, ?, ?, ?)",
                       (owner, jid, first, full, push, business))

    def add_mapping(self, lid=LID, phone=PHONE):
        with sqlite3.connect(self.contacts) as db:
            db.execute("INSERT INTO whatsmeow_lid_map VALUES (?, ?)",
                       (lid.split("@")[0], phone.split("@")[0]))

    def test_mapped_full_name_outranks_lid_profile_and_preserves_jid(self):
        self.add_chat(LID, "90000001")
        self.add_mapping()
        self.add_contact(LID, push="Different Profile")
        self.add_contact(PHONE, full="Saved Person 🧡", first="Saved")
        chat = whatsapp.get_chat(LID)
        self.assertEqual(chat.name, "Saved Person 🧡")
        self.assertEqual(chat.jid, LID)
        contact = whatsapp.search_contacts("saved")[0]
        self.assertEqual((contact.name, contact.jid, contact.phone_number),
                         ("Saved Person 🧡", LID, "12340001"))
        self.assertEqual(whatsapp.search_contacts("12340001")[0].jid, LID)
        self.assertEqual(whatsapp.get_direct_chat_by_contact("12340001").jid, LID)
        self.assertEqual(whatsapp.get_contact_chats(LID)[0].name, "Saved Person 🧡")
        self.assertEqual(whatsapp.get_sender_name(LID), "Saved Person 🧡")
        self.assertEqual(whatsapp.get_sender_name("90000001"), "Saved Person 🧡")

    def test_numeric_names_refresh_and_no_process_cache(self):
        self.add_chat(PHONE, "+1234 0001")
        self.add_contact(PHONE, full="Original Saved 🐱")
        self.assertEqual(whatsapp.get_chat(PHONE).name, "Original Saved 🐱")
        with sqlite3.connect(self.contacts) as db:
            db.execute("UPDATE whatsmeow_contacts SET full_name = ?", ("Updated Saved 🐱",))
        self.assertEqual(whatsapp.list_chats()[0].name, "Updated Saved 🐱")
        self.assertEqual(whatsapp.search_contacts("updated")[0].name, "Updated Saved 🐱")
        self.assertEqual(whatsapp.search_contacts("original"), [])

    def test_profile_and_other_name_fallbacks_preserve_human_chat_name(self):
        self.add_chat(LID, "90000001")
        self.add_contact(LID, push="Profile Only")
        self.assertEqual(whatsapp.get_chat(LID).name, "Profile Only")
        self.assertEqual(whatsapp.search_contacts("profile")[0].phone_number, "90000001")
        # Without a map this compatibility value is the LID, not a recovered phone.
        with sqlite3.connect(self.contacts) as db:
            db.execute("UPDATE whatsmeow_contacts SET first_name = ?", ("Stored First",))
        self.assertEqual(whatsapp.get_chat(LID).name, "Stored First")
        with sqlite3.connect(self.contacts) as db:
            db.execute("UPDATE whatsmeow_contacts SET first_name = '', business_name = ?", ("Business Name",))
        self.assertEqual(whatsapp.get_chat(LID).name, "Business Name")
        with sqlite3.connect(self.messages) as db:
            db.execute("UPDATE chats SET name = ?", ("Local Name 🪴",))
        self.assertEqual(whatsapp.get_chat(LID).name, "Local Name 🪴")

    def test_saved_names_are_not_split_or_normalized(self):
        self.add_chat(PHONE, "12340001")
        self.add_contact(PHONE, full="  Saved @ Home 🧡  ", first="Short")
        self.assertEqual(whatsapp.get_chat(PHONE).name, "  Saved @ Home 🧡  ")

    def test_groups_untouched_and_excluded_from_contact_search(self):
        jid = "12340001@g.us"
        self.add_chat(jid, "Group 🏡")
        self.add_contact(jid, full="Wrong contact name")
        self.assertEqual(whatsapp.get_chat(jid).name, "Group 🏡")
        self.assertEqual(whatsapp.list_chats(query="Group")[0].name, "Group 🏡")
        self.assertEqual(whatsapp.search_contacts("Group"), [])
        self.assertEqual(whatsapp.get_contact_chats(jid)[0].name, "Group 🏡")

    def test_missing_auxiliary_db_does_not_create_it(self):
        self.contacts.unlink()
        self.add_chat(PHONE, "Original 🐱")
        self.assertEqual(whatsapp.get_chat(PHONE).name, "Original 🐱")
        self.assertEqual(whatsapp.search_contacts("Original")[0].name, "Original 🐱")
        self.assertFalse(self.contacts.exists())

    def test_older_db_missing_tables_falls_back(self):
        self.contacts.unlink()
        with sqlite3.connect(self.contacts) as db:
            db.execute("CREATE TABLE legacy (value TEXT)")
        self.add_chat(PHONE, "Legacy Name")
        self.assertEqual(whatsapp.list_chats()[0].name, "Legacy Name")

    def test_older_db_missing_name_fields_and_lid_table(self):
        self.contacts.unlink()
        self.make_contacts(fields="push_name TEXT")
        with sqlite3.connect(self.contacts) as db:
            db.execute("DROP TABLE whatsmeow_lid_map")
            db.execute("INSERT INTO whatsmeow_contacts VALUES (?, ?, ?)", (OWNER, LID, "Old Profile"))
        self.add_chat(LID, "90000001")
        self.assertEqual(whatsapp.get_chat(LID).name, "Old Profile")

    def test_unreadable_or_invalid_auxiliary_db_falls_back(self):
        self.add_chat(PHONE, "Safe Original")
        self.contacts.write_bytes(b"not a SQLite database")
        self.assertEqual(whatsapp.get_chat(PHONE).name, "Safe Original")
        opener = whatsapp._open_readonly
        def denied(path):
            if Path(path) == self.contacts:
                raise sqlite3.OperationalError("access denied")
            return opener(path)
        with patch.object(whatsapp, "_open_readonly", side_effect=denied):
            self.assertEqual(whatsapp.get_chat(PHONE).name, "Safe Original")

    def test_multiple_devices_fail_closed_instead_of_leaking_names(self):
        self.add_chat(LID, "90000001")
        self.add_mapping()
        self.add_contact(PHONE, full="Device One Name")
        self.add_contact(PHONE, full="Device Two Name", owner="8000:1@s.whatsapp.net")
        with sqlite3.connect(self.contacts) as db:
            db.execute("INSERT INTO whatsmeow_device VALUES (?)", ("8000:1@s.whatsapp.net",))
        self.assertEqual(whatsapp.get_chat(LID).name, "90000001")
        self.assertEqual(whatsapp.search_contacts("Device"), [])
        self.assertEqual(whatsapp.search_contacts("90000001")[0].phone_number, "90000001")

    def test_single_device_queries_exclude_other_owner_contacts(self):
        self.add_chat(PHONE, "12340001")
        self.add_contact(PHONE, full="Correct Owner")
        self.add_contact(PHONE, full="Wrong Owner", owner="8000:1@s.whatsapp.net")
        self.assertEqual(whatsapp.get_chat(PHONE).name, "Correct Owner")
        self.assertEqual(whatsapp.search_contacts("Wrong"), [])

    def test_filtering_and_name_order_precede_pagination(self):
        names = ["Zulu", "Alpha", "Charlie", "Bravo"]
        for index, name in enumerate(names):
            jid = f"{100 + index}@s.whatsapp.net"
            self.add_chat(jid, str(100 + index))
            self.add_contact(jid, full=f"Match {name}")
        chats = whatsapp.list_chats(query="match", sort_by="name", limit=2, page=1)
        self.assertEqual([chat.name for chat in chats], ["Match Charlie", "Match Zulu"])
        self.assertEqual(whatsapp.list_chats(query="alpha", limit=1)[0].name, "Match Alpha")
        self.assertEqual([c.name for c in whatsapp.search_contacts("MATCH")],
                         ["Match Alpha", "Match Bravo", "Match Charlie", "Match Zulu"])
        self.assertEqual(whatsapp.list_chats(query="100")[0].jid, "100@s.whatsapp.net")

    def test_contact_cap_applies_after_resolved_filter_and_sort(self):
        for index in range(60):
            jid = f"{1000 + index}@s.whatsapp.net"
            self.add_chat(jid, str(1000 + index), message=False)
            self.add_contact(jid, full=f"Match {59 - index:02d}")
        contacts = whatsapp.search_contacts("Match")
        self.assertEqual(len(contacts), 50)
        self.assertEqual([c.name for c in contacts], [f"Match {index:02d}" for index in range(50)])

    def test_include_last_message_false_and_chat_without_messages(self):
        self.add_chat(PHONE, "12340001", message=False)
        self.add_contact(PHONE, full="No Messages")
        for chat in [whatsapp.list_chats(include_last_message=False)[0],
                     whatsapp.get_chat(PHONE, include_last_message=False), whatsapp.get_chat(PHONE)]:
            self.assertEqual(chat.name, "No Messages")
            self.assertEqual((chat.last_message, chat.last_sender, chat.last_is_from_me), (None, None, None))

    def test_message_names_and_exact_sender_lookup(self):
        self.add_chat(PHONE, "12340001")
        self.add_contact(PHONE, full="Saved Sender 🧡")
        self.assertIn("Chat: Saved Sender 🧡", whatsapp.list_messages(include_context=False))
        self.assertIn("From: Saved Sender 🧡", whatsapp.list_messages(include_context=True))
        context = whatsapp.get_message_context(PHONE)
        self.assertEqual(context.message.chat_name, "Saved Sender 🧡")
        self.assertIn("Saved Sender 🧡", whatsapp.get_last_interaction(PHONE))
        self.assertEqual(whatsapp.get_sender_name("3400"), "3400")
        self.assertIsNone(whatsapp.get_direct_chat_by_contact("3400"))
        self.add_contact("999@s.whatsapp.net", full="Contact Without Chat")
        self.assertEqual(whatsapp.get_sender_name("999@s.whatsapp.net"), "Contact Without Chat")
        self.assertEqual(whatsapp.get_sender_name("999"), "Contact Without Chat")

    def test_read_only_connections_and_unchanged_database_bytes(self):
        self.add_chat(LID, "90000001")
        self.add_mapping()
        self.add_contact(PHONE, full="Read Only Name")
        paths = [self.messages, self.contacts]
        before = {path: hashlib.sha256(path.read_bytes()).digest() for path in paths}
        statements = []
        opener = whatsapp._open_readonly
        def monitored(path):
            db = opener(path)
            db.set_trace_callback(statements.append)
            # SQLite enforces mode=ro, independently of any authorizer or Python code.
            with self.assertRaises(sqlite3.OperationalError):
                db.execute("CREATE TABLE must_not_exist (value TEXT)")
            return db
        with patch.object(whatsapp, "_open_readonly", side_effect=monitored):
            whatsapp.get_chat(LID)
            whatsapp.list_chats()
            whatsapp.list_chats(include_last_message=False)
            whatsapp.search_contacts("Read")
            whatsapp.get_contact_chats(LID)
            whatsapp.get_sender_name(LID)
            whatsapp.list_messages()
            whatsapp.get_last_interaction(LID)
            whatsapp.get_direct_chat_by_contact("12340001")
        self.assertEqual(before, {path: hashlib.sha256(path.read_bytes()).digest() for path in paths})
        self.assertTrue(statements)
        self.assertTrue(all(sql.lstrip().upper().startswith(("SELECT", "PRAGMA TABLE_INFO", "CREATE TABLE MUST_NOT_EXIST"))
                            for sql in statements))
        self.assertEqual({p.name for p in Path(self.temp.name).iterdir()}, {"messages.db", "whatsapp.db"})


if __name__ == "__main__":
    unittest.main()
