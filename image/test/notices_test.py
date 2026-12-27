#!/usr/bin/env python3
"""Test how image/notices.py puts the kinds of machines together, without the internet:
python3 -I image/test/notices_test.py"""
import os
import sys
import unittest

sys.dont_write_bytecode = True
sys.path.insert(0, os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
import notices


class NoticesTest(unittest.TestCase):
    def setUp(self):
        self.of = {}
        for name, value in (("modules_of", lambda p: self.of[p]), ("go", lambda *a: self.of[a[-1]])):
            self.addCleanup(setattr, notices, name, getattr(notices, name))
            setattr(notices, name, value)

    def test_all_kinds_of_published_images(self):
        self.assertEqual(notices.ARCHES, ("amd64", "arm64"))

    def test_parts_of_one_kind_only(self):
        same, x86, arm = ("a", "v1", ""), ("b", "v1", ""), ("a", "v2", "")
        self.of = {"1/gh": [same, x86], "2/gh": [same, arm], "1/docker": [], "2/docker": []}
        found = notices.together({"amd64": ["1/gh", "1/docker"], "arm64": ["2/docker", "2/gh"]})
        self.assertEqual(found, {"gh": {same, x86, arm}, "docker": set()})

    def test_program_that_says_nothing(self):
        self.of = {"1/gh": [("a", "v1", "")], "2/gh": []}
        with self.assertRaisesRegex(SystemExit, "gh for arm64 does not say"):
            notices.together({"amd64": ["1/gh"], "arm64": ["2/gh"]})

    def test_program_of_one_kind_only(self):
        self.of = {"1/gh": [("a", "v1", "")], "2/gh": [("a", "v1", "")], "2/more": [("a", "v1", "")]}
        with self.assertRaisesRegex(SystemExit, "not the same programs"):
            notices.together({"amd64": ["1/gh"], "arm64": ["2/gh", "2/more"]})

    def test_versions_of_runc(self):
        line = "\tmod\tgithub.com/opencontainers/runc\tv%s\t"
        self.of = {"1/runc": line % "1.4.0", "2/runc": line % "1.4.0"}
        programs = {"amd64": ["1/gh", "1/runc"], "arm64": ["2/runc"]}
        self.assertEqual(notices.runc_version(programs), "1.4.0")
        self.of["2/runc"] = line % "1.4.1"
        with self.assertRaisesRegex(SystemExit, "not one version of runc"):
            notices.runc_version(programs)


if __name__ == "__main__":
    unittest.main()
