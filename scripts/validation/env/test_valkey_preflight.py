"""从仓库根目录运行 python3 -B scripts/validation/env/test_valkey_preflight.py。"""

import subprocess
import sys
import tempfile
import unittest
from pathlib import Path
from unittest.mock import patch

sys.path.insert(0, str(Path(__file__).resolve().parent))
import setup_cluster
from setup_cluster import vlib


class ServerPreflightTest(unittest.TestCase):
    def test_stale_binary_is_not_started(self):
        with tempfile.TemporaryDirectory() as d:
            path = Path(d) / "codis-server"
            proc = vlib.ManagedProcess("server", [path, "server.conf"], d, Path(d) / "output")
            with patch.object(vlib, "run", return_value={"stdout": "Other server v=9.2.1"}), \
                    patch.object(vlib.subprocess, "Popen") as start, self.assertRaises(vlib.ValidationError):
                proc.start()
            start.assert_not_called()
            with patch.object(vlib, "run", return_value={"stdout": "Valkey server v=9.2.1 sha=test"}):
                self.assertEqual(vlib.require_valkey_server(path), path.resolve())

    def test_restart_hook_checks_server_first(self):
        with tempfile.TemporaryDirectory() as d:
            root = Path(d)
            binary = root / "bin" / "codis-server"
            binary.parent.mkdir()
            hook = setup_cluster.write_pitr_restart_script(root / "restart.sh", root, [])
            for version, expected in (("Other server v=9.2.1 sha=test", 1),
                                      ("Valkey server v=9.2.1 sha=test", 0)):
                binary.write_text("#!/bin/sh\necho '{}'\n".format(version))
                binary.chmod(0o700)
                result = subprocess.run(["sh", hook], capture_output=True, timeout=5)
                self.assertEqual(result.returncode, expected, result.stderr)


if __name__ == "__main__":
    unittest.main()
