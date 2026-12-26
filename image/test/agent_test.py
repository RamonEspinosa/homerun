"""Tests of the guest agent that need no VM: python3 image/test/agent_test.py"""
import importlib.machinery
import importlib.util
import io
import os
import subprocess
import sys
import threading
import time
import unittest

sys.dont_write_bytecode = True
path = os.path.join(os.path.dirname(os.path.abspath(__file__)), "../rootfs/usr/lib/ci-runners/agent")
loader = importlib.machinery.SourceFileLoader("agent", path)
agent = importlib.util.module_from_spec(importlib.util.spec_from_loader("agent", loader))
loader.exec_module(agent)


class Agent(unittest.TestCase):
    def setUp(self):
        self.ran, self.fail = [], []  # Commands, and the beginnings of those that fail.
        self.saved = agent.run, os.makedirs, agent.HEAR_LIMIT
        agent.run, os.makedirs = self.run_command, lambda *_, **__: None

    def tearDown(self):
        agent.run, os.makedirs, agent.HEAR_LIMIT = self.saved

    def run_command(self, *command, check=True, timeout=None):
        text = " ".join(command)
        self.ran.append(text)
        failed = next((f for f in self.fail if text.startswith(f)), None)
        if failed:
            self.fail.remove(failed)
            if check:
                raise subprocess.CalledProcessError(1, command)
        return subprocess.CompletedProcess(command, 1 if failed else 0, "")

    def test_docker_starts_once_with_a_good_cache(self):
        storage = agent.Storage()
        storage.cache = {"id": "x"}
        storage.start_docker()
        self.assertEqual(self.ran[-1], "systemctl start docker.service")
        self.assertFalse([c for c in self.ran if c.startswith("find")])

    def test_docker_data_that_breaks_docker_is_deleted(self):
        storage = agent.Storage()
        storage.cache = {"id": "x"}
        self.fail = ["systemctl start"]
        storage.start_docker()
        self.assertIn("find /var/lib/docker -mindepth 1 -delete", self.ran)
        self.assertIn("find /var/lib/containerd -mindepth 1 -delete", self.ran)
        self.assertLess(self.ran.index("systemctl stop docker.socket docker.service containerd.service"),
                        self.ran.index("find /var/lib/docker -mindepth 1 -delete"))
        self.assertEqual(self.ran[-1], "systemctl start docker.service")

    def test_without_a_cache_docker_must_start_and_nothing_is_tidied(self):
        storage = agent.Storage()
        self.fail = ["systemctl start"]
        with self.assertRaises(subprocess.CalledProcessError):
            storage.start_docker()
        self.ran.clear()
        self.assertFalse(storage.release())
        self.assertEqual(self.ran, [])

    def test_every_cache_that_a_job_is_told_of_has_a_folder(self):
        for name, value in agent.JOB_ENV.items():
            if value.startswith(agent.KEEP + "/"):
                self.assertIn(value.removeprefix(agent.KEEP + "/"), agent.CACHE_FOLDERS, name)
        self.assertEqual(agent.JOB_ENV["ANDROID_HOME"], agent.JOB_ENV["ANDROID_SDK_ROOT"])

    def test_a_newer_runner_covers_the_images_own(self):
        chown, size, opened = os.chown, agent.await_size, open
        ro = ["1"]
        os.chown = lambda *_: None
        agent.await_size = lambda device, size: self.ran.append(f"size {device} {size}")
        agent.open = lambda path, *_: io.StringIO(ro[0])
        try:
            agent.use_runner({"device": "vde", "size": 4096})
            self.assertEqual(self.ran[0], "size /dev/vde 4096")
            self.assertIn("mount -t erofs -o ro,nosuid,nodev /dev/vde /run/ci-runners/runner", self.ran)
            self.assertTrue(self.ran[-1].startswith("mount -t overlay") and self.ran[-1].endswith("/opt/actions-runner"))
            ro[0] = "0"  # A job could change what the next one runs.
            self.ran.clear()
            with self.assertRaises(ValueError):
                agent.use_runner({"device": "vde", "size": 4096})
            self.assertEqual([c for c in self.ran if c.startswith("mount")], [])
        finally:
            os.chown, agent.await_size = chown, size
            del agent.open

    def test_only_the_disks_of_the_contract_can_be_a_runner(self):
        self.assertIsNone(agent.check_runner(None))
        self.assertTrue(agent.check_runner({"device": "vdc", "size": 1}))
        for bad in ("vdc", {}, {"device": "vda", "size": 1}, {"device": "vdc/../vda", "size": 1},
                    {"device": "vdc", "size": "1"}, {"device": "vdc", "size": True}, {"size": 1}):
            with self.assertRaises(ValueError):
                agent.check_runner(bad)

    def test_a_job_does_not_start_without_a_runner(self):
        said, states = [], []
        start = {"type": "start", "jit_config": "x"}

        class Channel:
            open = lambda _, state: states.append(state)
            set_state = lambda _, state: states.append(state)
            receive = lambda *_: start
        saved = agent.Channel, agent.has_runner, agent.power_off, agent.run_job, agent.use_runner
        agent.Channel, agent.power_off, agent.open = Channel, lambda _: None, lambda *_: io.StringIO("v")
        agent.run_job = lambda *_: said.append("job") or 0
        agent.use_runner = lambda _: said.append("disk")
        scratch, agent.Storage.use_scratch = agent.Storage.use_scratch, lambda _: None
        folders, agent.Storage.make_folders = agent.Storage.make_folders, lambda *_: None
        try:
            for inside, disk, contract, want in ((True, False, 1, ["job"]), (True, True, 1, ["disk", "job"]),
                                                 (False, True, 2, ["disk", "job"]), (False, False, 2, [])):
                agent.has_runner = lambda: inside
                start.pop("runner", None)
                if disk:
                    start["runner"] = {"device": "vdc", "size": 1}
                said.clear(), states.clear()
                agent.main()
                self.assertEqual(said, want)
                self.assertEqual(states[0]["contract"], contract)
                self.assertEqual(states[-1]["type"], "finished" if want else "error")
        finally:
            agent.Channel, agent.has_runner, agent.power_off, agent.run_job, agent.use_runner = saved
            agent.Storage.use_scratch, agent.Storage.make_folders = scratch, folders
            del agent.open

    def test_the_vm_ends_once_the_host_heard(self):
        class Channel:
            connected = threading.Event()
        class Libc:
            def reboot(self, _):
                Channel.ended = time.monotonic()
        load, agent.ctypes.CDLL = agent.ctypes.CDLL, lambda _: Libc()
        try:
            Channel.connected.set()
            began = time.monotonic()
            threading.Timer(0.5, Channel.connected.clear).start()
            agent.power_off(Channel)
            self.assertGreaterEqual(Channel.ended - began, 0.5)
            self.assertLess(Channel.ended - began, 3)
            Channel.connected.set()  # A host that never hangs up.
            agent.HEAR_LIMIT = 0.1
            agent.power_off(Channel)
        finally:
            agent.ctypes.CDLL = load


unittest.main()
