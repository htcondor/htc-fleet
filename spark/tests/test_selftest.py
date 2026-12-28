"""What the self-test makes of what works in a job's container.
Run: python3 -m unittest discover tests"""
import io
import os
import tempfile
import unittest
from unittest import mock

from loading import load

self_test = load("self-test")
cs = self_test.cs

WORKS = {"SIF": "fuse", "GPU": "yes"}


class GpuDropped(unittest.TestCase):
    """In WSL a GPU that does not work in a job's container is dropped; on a Spark, and for
    anything but the GPU, the test fails."""

    def run_test(self, trials, gpu=True, wsl=True):
        """Run main with trial giving each of trials in turn, a result or a Failed. Returns
        the output, why the GPU was dropped, whether the test failed, and the trials' gpu."""
        calls = []

        def trial(_setting, with_gpu):
            calls.append(with_gpu)
            got = trials[len(calls) - 1]
            if isinstance(got, Exception):
                raise got
            return got

        out = io.StringIO()
        with tempfile.TemporaryDirectory() as d:
            broken = os.path.join(d, "gpu-broken")
            with open(broken, "w", encoding="utf-8") as f:
                f.write("from an earlier run\n")
            with mock.patch.object(self_test, "trial", side_effect=trial), \
                    mock.patch.object(cs, "settings", return_value={}), \
                    mock.patch.object(cs, "gpu_args", return_value=["--gpus", "all"] if gpu else []), \
                    mock.patch.object(cs, "wsl_gpu", return_value=wsl), mock.patch.object(cs, "GPU_BROKEN", broken), \
                    mock.patch.object(self_test, "say"), mock.patch("sys.stdout", out):
                failed = None
                try:
                    self_test.main()
                except SystemExit as e:
                    failed = str(e)
            why = cs.read(broken)
        return out.getvalue(), why, failed, calls

    def test_a_gpu_that_works(self):
        out, why, failed, calls = self.run_test([WORKS])
        self.assertEqual((out, why, failed, calls), ('HasSIF = True\nSifMethod = "fuse"\n', None, None, [True]))

    def test_wsl_drops_a_gpu_the_job_does_not_see(self):
        out, why, failed, calls = self.run_test([{"SIF": "fuse", "GPU": "no"}])
        self.assertEqual((failed, calls), (None, [True]))
        self.assertTrue(out.endswith("\nHTC_EP_GPU_BROKEN = true\n"), out)
        self.assertEqual(why, "a job's container does not see the GPU\n")

    def test_wsl_drops_a_gpu_that_breaks_the_job(self):
        out, why, failed, calls = self.run_test([self_test.Failed("a job's container did not run"), WORKS])
        self.assertEqual((failed, calls), (None, [True, False]))
        self.assertIn("HasSIF = True\n", out)
        self.assertIn("HTC_EP_GPU_BROKEN = true\n", out)
        self.assertEqual(why, "a job's container with the GPU failed: a job's container did not run\n")

    def test_what_is_not_the_gpu_still_fails(self):
        _, _, failed, calls = self.run_test([self_test.Failed("jobs are not under x"), self_test.Failed("jobs are not under x")])
        self.assertEqual((failed, calls), ("self-test: jobs are not under x", [True, False]))

    def test_a_spark_fails(self):
        for trials in ([{"SIF": "fuse", "GPU": "no"}], [self_test.Failed("a job's container did not run")]):
            out, why, failed, calls = self.run_test(trials, wsl=False)
            self.assertTrue(failed.startswith("self-test: a job's container"), failed)
            self.assertEqual((out, why, calls), ("", None, [True]))

    def test_without_a_gpu(self):
        for wsl in (True, False):
            out, why, failed, calls = self.run_test([{"SIF": "no", "GPU": "no"}], gpu=False, wsl=wsl)
            self.assertEqual((out, why, failed, calls), ('HasSIF = False\nSifMethod = "no"\n', None, None, [False]))


if __name__ == "__main__":
    unittest.main()
