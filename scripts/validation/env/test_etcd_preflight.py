"""从仓库根目录运行 python3 -B scripts/validation/env/test_etcd_preflight.py。"""

import json
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import setup_cluster
from setup_cluster import vlib


class PreflightTest(unittest.TestCase):
    endpoint = "http://127.0.0.1:2379"

    def test_tool_failure_is_not_an_empty_product(self):
        for result in (None, {"returncode": 1}, {"returncode": -1}, {"timed_out": True, "returncode": 0}):
            with patch.object(vlib, "etcdctl", return_value=result), self.assertRaises(vlib.ValidationError):
                vlib.etcdctl_keys(None, self.endpoint, "/codis3/demo/")
        with patch.object(vlib, "etcdctl", return_value={"returncode": 0, "stdout": ""}):
            self.assertEqual(vlib.etcdctl_keys(None, self.endpoint, "/codis3/demo/"), [])

    def test_no_password_in_command(self):
        with patch.object(vlib, "run") as run, patch.object(vlib, "find_etcd_binary", return_value="etcdctl"):
            vlib.etcdctl(None, self.endpoint, "get", "test", user="test:private-value")
            self.assertNotIn("private-value", str(run.call_args.args))
            self.assertEqual(run.call_args.kwargs["env"]["ETCDCTL_PASSWORD"], "private-value")

    def test_no_codis_service_started_on_invalid_result(self):
        report = dict(endpoints=[self.endpoint], versions=["3.7.4"], file_endpoints=False,
                      cluster_id="ab", namespace_keys=1)
        for result in ({"returncode": -1}, {"returncode": 1, "stderr": "TLS failed"},
                       {"returncode": 0, "stdout": "{}"}, {"returncode": 0, "stdout": json.dumps(report)},
                       {"returncode": 0, "stdout": json.dumps(dict(report, namespace_keys=None))},
                       {"returncode": 0, "stdout": json.dumps(dict(report, versions=["3.6.1"], namespace_keys=0))}):
            with tempfile.TemporaryDirectory() as tmp, patch.object(vlib, "require_binaries"), \
                    patch.object(vlib, "find_etcd_binary", return_value=None), \
                    patch.object(vlib, "ManagedProcess") as process, patch.object(vlib, "run", return_value=result):
                code = setup_cluster.main(["--workdir", str(Path(tmp) / "cluster"), "--product", "demo",
                                           "--etcd-endpoints", self.endpoint])
                self.assertEqual(code, 1)
                process.assert_not_called()

    def test_external_config_and_credentials(self):
        report = dict(endpoints=[self.endpoint], versions=["3.7.4"], file_endpoints=True,
                      cluster_id="ab", namespace_keys=0)
        with patch.object(vlib, "run", return_value={"returncode": 0, "stdout": json.dumps(report)}) as run:
            result = setup_cluster.check_coordinator("admin", None, "test.toml", "demo", "test:private-value")
            self.assertEqual(result, report)
            self.assertNotIn("private-value", str(run.call_args.args))
            self.assertIn("test.toml", run.call_args.args[0])
            self.assertEqual(run.call_args.kwargs["env"]["CODIS_ETCDCTL_USER"], "test:private-value")


if __name__ == "__main__":
    unittest.main()
