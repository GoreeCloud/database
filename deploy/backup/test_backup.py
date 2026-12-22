"""Tests of the copy and status logic. They need no engine and no Docker."""

import datetime
import errno
import importlib.machinery
import importlib.util
import json
import os
import pathlib
import shutil
import subprocess
import sys
import tempfile
import unittest
import unittest.mock

HERE = pathlib.Path(__file__).parent
loader = importlib.machinery.SourceFileLoader("gc_database_backup", str(HERE / "gc-database-backup"))
sys.dont_write_bytecode = True
module = importlib.util.module_from_spec(importlib.util.spec_from_loader("gc_database_backup", loader))
loader.exec_module(module)
Refused = module.Refused


class CopyTest(unittest.TestCase):
    def setUp(self):
        # /dev/shm is a real mount, so the drive check runs as it does in use.
        self.drive = pathlib.Path(tempfile.mkdtemp(dir="/dev/shm", prefix="gc-backup-test-"))
        self.addCleanup(shutil.rmtree, self.drive, True)
        self.work = pathlib.Path(tempfile.mkdtemp(prefix="gc-backup-test-"))
        self.addCleanup(shutil.rmtree, self.work, True)
        source, kind = module.mounted_at("/dev/shm")
        self.config = {
            "state": str(self.work / "state"), "repository": str(self.work / "repo"),
            "copy": {"mount": "/dev/shm", "fstype": kind, "source": source, "path": str(self.drive / "copy"), "min_free_bytes": 1},
            "max_age_hours": {"copy": 1},
        }
        self.put("archive/gc/archive.info", b"index 1")
        self.put("backup/gc/backup.info", b"index 1")
        for i in range(30):
            self.put(f"archive/gc/18-1/0000000100000000/segment{i:02}", os.urandom(100))
        self.put("backup/gc/20261222-010101F/backup.manifest", b"manifest")
        self.put("backup/gc/20261222-010101F/bundle/1", os.urandom(5000))
        self.b = module.Backup(self.config)

    def put(self, name, data):
        path = self.work / "repo" / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)

    def repo(self, name):
        return self.work / "repo" / name

    def copied(self):
        root = self.drive / "copy"
        return {str(p.relative_to(root)): p.read_bytes() for p in root.rglob("*") if p.is_file() and p.name != module.MARKER}

    def original(self):
        return {str(p.relative_to(self.work / "repo")): p.read_bytes() for p in (self.work / "repo").rglob("*") if p.is_file()}

    def refuse(self, text, call=None):
        before = self.copied() if (self.drive / "copy").exists() else None
        with self.assertRaisesRegex(Refused, text):
            (call or self.b.copy)()
        self.assertEqual(before, self.copied() if (self.drive / "copy").exists() else None, "a refusal changed the copy")

    def test_copy_is_exact_and_repeatable(self):
        self.b.enroll()
        self.assertGreater(self.b.copy()["added_bytes"], 5000)
        self.assertEqual(self.copied(), self.original())
        self.assertEqual(self.b.copy()["added_bytes"], 0)
        self.put("archive/gc/18-1/0000000100000000/segment99", b"new")
        self.put("backup/gc/backup.info", b"index 2")
        self.b.copy()
        self.assertEqual(self.copied(), self.original())

    def test_damaged_or_missing_copy_is_repaired(self):
        self.b.enroll()
        self.b.copy()
        (self.drive / "copy/backup/gc/20261222-010101F/bundle/1").unlink()
        self.b.copy()
        self.assertEqual(self.copied(), self.original())

    def test_unfinished_work_is_not_copied(self):
        self.b.enroll()
        self.put("backup/gc/20261223-010101F/bundle/1", b"half")
        self.put("backup/gc/20261223-010101F/backup.manifest.copy", b"half")
        self.put("archive/gc/18-1/0000000100000000/x.pgbackrest.tmp", b"half")
        self.repo("backup/gc/latest").symlink_to("20261222-010101F")
        self.b.copy()
        self.assertFalse([n for n in self.copied() if "20261223" in n or n.endswith(".tmp") or "latest" in n])
        self.put("backup/gc/20261223-010101F/backup.manifest", b"done")
        self.b.copy()
        self.assertIn("backup/gc/20261223-010101F/bundle/1", self.copied())

    def test_index_never_lists_a_missing_backup(self):
        self.b.enroll()
        self.b.copy()
        real = self.b.scan

        def finish_during_scan():
            found = real()
            self.put("backup/gc/20261224-010101F/backup.manifest", b"late")
            self.put("backup/gc/backup.info", b"index with late backup")
            return found

        self.b.scan = finish_during_scan
        self.b.copy()
        self.assertEqual(self.copied()["backup/gc/backup.info"], b"index 1")
        self.b.scan = real
        self.b.copy()
        self.assertEqual(self.copied(), self.original())

    def test_expired_files_leave_one_run_later(self):
        self.b.enroll()
        self.b.copy()
        old = "archive/gc/18-1/0000000100000000/segment00"
        self.repo(old).unlink()
        self.b.copy()
        self.assertIn(old, self.copied())
        self.b.copy()
        self.assertEqual(self.copied(), self.original())

    def test_suspicious_sources_are_refused(self):
        self.b.enroll()
        self.b.copy()
        name = "backup/gc/20261222-010101F/bundle/1"
        good = self.repo(name).read_bytes()
        self.put(name, b"encrypted by someone else")
        self.refuse("changed")
        self.put(name, good)
        shutil.rmtree(self.repo("archive/gc/18-1"))
        self.refuse("disappeared")
        shutil.rmtree(self.work / "repo")
        self.refuse("not a backup repository")

    def test_storage_failure_during_a_copy_is_reported_and_recovered(self):
        self.b.enroll()
        self.b.copy()
        self.put("backup/gc/20261225-010101F/backup.manifest", b"new")
        self.put("backup/gc/20261225-010101F/bundle/1", b"new")
        self.put("backup/gc/backup.info", b"index 2")
        real, calls = os.fsync, []

        def fail(fd):
            if "bundle" in os.readlink(f"/proc/self/fd/{fd}"):
                calls.append(fd)
                raise OSError(errno.EIO, os.strerror(errno.EIO))
            real(fd)

        with unittest.mock.patch.object(module.os, "fsync", fail), self.assertRaises(OSError):
            self.b.copy()
        self.assertEqual(len(calls), 1)
        self.assertEqual(self.copied()["backup/gc/backup.info"], b"index 1", "the index lists a backup that did not arrive")
        self.assertEqual(self.b.status(), ["copy: last run failed: Input/output error"])
        self.b.copy()
        self.assertEqual(self.copied(), self.original())
        self.assertEqual(self.b.status(), [])

    def test_wrong_storage_is_refused(self):
        self.refuse("not enrolled")
        self.b.enroll()
        self.refuse("already enrolled", self.b.enroll)
        for change, text in (
            ({"mount": str(self.work)}, "not mounted"), ({"fstype": "ext4"}, "different drive"), ({"source": "other"}, "different drive"),
            ({"uuid": "00000000-dead"}, "different drive"), ({"path": str(self.work / "elsewhere")}, "outside"), ({"min_free_bytes": 1 << 60}, "nearly full"),
        ):
            with self.subTest(text=text, change=change):
                config = {**self.config, "copy": {**self.config["copy"], **change}}
                self.refuse(text, module.Backup(config).copy)
        self.assertFalse((self.work / "elsewhere").exists())
        (self.drive / "copy" / module.MARKER).write_text('{"id": "another"}')
        self.refuse("not the enrolled")

    def test_enroll_needs_an_empty_folder(self):
        (self.drive / "copy").mkdir()
        (self.drive / "copy/family-photo").write_bytes(b"keep")
        self.refuse("not empty", self.b.enroll)

    def test_status_reports_missed_and_failed_work(self):
        self.assertEqual(self.b.status(), ["copy: has never succeeded"])
        self.b.enroll()
        self.b.copy()
        self.assertEqual(self.b.status(), [])
        record = self.b.read("copy.json", {})
        old = (module.now() - datetime.timedelta(hours=2)).isoformat()
        record["good"]["started"] = record["last"]["started"] = old
        self.b.write("copy.json", record)
        self.assertIn("more than 1 hours ago", self.b.status()[0])
        self.b.copy()
        (self.drive / "copy" / module.MARKER).unlink()
        with self.assertRaises(Refused):
            self.b.copy()
        self.assertEqual(self.b.status(), ["copy: last run failed: the copy folder is missing or not enrolled"])

    def test_command_line(self):
        path = self.work / "config.json"
        path.write_text(json.dumps(self.config))
        call = lambda *a: subprocess.run([sys.executable, HERE / "gc-database-backup", "--config", path, *a], capture_output=True, text=True)
        path.chmod(0o644)
        self.assertEqual(call("status").returncode, 3)
        path.chmod(0o600)
        self.assertEqual(call("status").returncode, 1)
        self.assertEqual(call("enroll").returncode, 0)
        self.assertEqual(call("copy").returncode, 0)
        self.assertEqual(call("status").returncode, 0)
        self.assertEqual(call("enroll").returncode, 3)
        self.assertEqual(call("unknown").returncode, 2)


if __name__ == "__main__":
    unittest.main()
