"""What is killed when memory runs out. Run: python3 -m unittest discover tests"""
import io
import os
import re
import tempfile
import unittest
from unittest import mock

from loading import load

evict = load("evict")
TOP = os.path.join(os.path.dirname(os.path.abspath(__file__)), "..")


class Kill(unittest.TestCase):
    def test_daemons_are_spared_and_the_starter_goes_first(self):
        names = {1: "ep", 11: "condor_startd", 12: "curl_plugin", 13: "condor_starter", 14: "condor_master",
                 15: "evict", 16: "skopeo"}
        killed = []
        with mock.patch.object(evict.glob, "glob", return_value=[f"/proc/{p}/comm" for p in names]), \
                mock.patch.object(evict.cs, "read", side_effect=lambda p: names[int(p.split("/")[2])] + "\n"), \
                mock.patch.object(evict.os, "kill", side_effect=lambda pid, _: killed.append(pid)):
            self.assertEqual(evict.kill_starters(), 3)
        self.assertEqual(killed, [13, 12, 16])

    def test_containers_go_through_their_common_cgroup(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(evict, "JOBS", d + "/htc-jobs.slice"):
            self.assertFalse(evict.kill_containers())
            os.mkdir(evict.JOBS)
            self.assertTrue(evict.kill_containers())
            with open(evict.JOBS + "/cgroup.kill", encoding="ascii") as f:
                self.assertEqual(f.read(), "1")

    def test_unreadable_limits_mean_the_default(self):
        for limits, want in (({}, 6144), ({"KILL_FREE_MB": "x"}, 6144), ({"KILL_FREE_MB": "700"}, 700)):
            with tempfile.TemporaryDirectory() as d, mock.patch.object(evict.cs, "LIMITS", d + "/limits"), \
                    mock.patch.object(evict.cs, "settings", return_value=limits), \
                    mock.patch.object(evict, "mem_total_mb", return_value=None), \
                    mock.patch.object(evict.cs.sys, "stderr", io.StringIO()):
                evict.cs.save_limits()
                self.assertEqual(evict.floor_mb(), want)

    def test_without_limits_a_small_machine_keeps_most_of_its_memory(self):
        """Without KillFreeMemory, the default would kill everything all the time on a PC with
        less free memory than 6144 MB."""
        for total, want in ((None, 6144), (131072, 6144), (8192, 512), (3000, 256)):
            with tempfile.TemporaryDirectory() as d, mock.patch.object(evict.cs, "LIMITS", d + "/limits"), \
                    mock.patch.object(evict, "mem_total_mb", return_value=total):
                self.assertEqual(evict.floor_mb(), want, total)
        with mock.patch.object(evict.cs, "read", return_value="MemTotal:        3072000 kB\nMemAvailable: 2000000 kB\n"):
            self.assertEqual(evict.mem_total_mb(), 3000)

    def test_missing_limits_are_told(self):
        with tempfile.TemporaryDirectory() as d, mock.patch.object(evict.cs, "LIMITS", d + "/limits"), \
                mock.patch.object(evict.cs, "settings", return_value={}), \
                mock.patch.object(evict.cs.sys, "stderr", io.StringIO()) as err:
            evict.cs.save_limits()
        self.assertIn("HTC_EP_KILL_FREE_MEMORY", err.getvalue())

    def test_what_htcondor_includes_is_there_before_the_limits_are_read(self):
        """condor_config_val fails without a file that the configuration includes, and then
        save_limits keeps nothing."""
        with open(os.path.join(TOP, "release", "ep.machine.conf"), encoding="utf-8") as f:
            included = re.findall(r"^include : /run/htc-ep-local/(\S+)$", f.read(), re.M)
        self.assertIn("detected.conf", included)
        with open(os.path.join(TOP, "files", "ep"), encoding="utf-8") as f:
            script = f.read().splitlines()
        reads = script.index("save_limits")
        for name in included:
            made = next(i for i, line in enumerate(script) if f'"$run/{name}"' in line and ">" in line)
            self.assertLess(made, reads, name)

    def test_whether_the_gpu_is_shared_is_kept(self):
        """The docker wrapper and owner-probe read HTC_EP_SHARE_GPU as the container started."""
        for limits, want in (({}, False), ({"SHARE_GPU": "false"}, False), ({"SHARE_GPU": "true"}, True)):
            with tempfile.TemporaryDirectory() as d, mock.patch.object(evict.cs, "LIMITS", d + "/limits"), \
                    mock.patch.object(evict.cs, "settings", return_value=limits), \
                    mock.patch.object(evict.cs.sys, "stderr", io.StringIO()):
                evict.cs.save_limits()
                self.assertEqual(evict.cs.gpu_shared(), want, limits)

    def test_the_limits_are_read_without_htcondor(self):
        """evict looks every second, so it reads what ep kept and runs nothing."""
        with tempfile.TemporaryDirectory() as d, mock.patch.object(evict.cs, "LIMITS", d + "/limits"):
            with mock.patch.object(evict.cs.subprocess, "run", return_value=mock.Mock(stdout="HTC_EP_KILL_FREE_MEMORY = 900\n")):
                evict.cs.save_limits()
            with mock.patch.object(evict.cs.subprocess, "run", side_effect=AssertionError("ran a program")):
                self.assertEqual(evict.floor_mb(), 900)
            os.remove(d + "/limits")
            with mock.patch.object(evict.cs.subprocess, "run", side_effect=AssertionError("ran a program")), \
                    mock.patch.object(evict, "mem_total_mb", return_value=None):
                self.assertEqual(evict.floor_mb(), 6144)


if __name__ == "__main__":
    unittest.main()
