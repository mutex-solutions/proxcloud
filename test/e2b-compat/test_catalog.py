"""Self-test of which templates catalog.py takes, without a network."""
import contextlib
import importlib.util
import io
import json
from pathlib import Path
import sys
import types
import unittest
from unittest import mock

sys.modules.setdefault("e2b", types.SimpleNamespace(Sandbox=object, SandboxQuery=object))
spec = importlib.util.spec_from_file_location("catalog", Path(__file__).with_name("catalog.py"))
catalog = importlib.util.module_from_spec(spec)
spec.loader.exec_module(catalog)


class CatalogTest(unittest.TestCase):
    def run_it(self, named, offered):
        """The exit code and the templates that were started, at a location where a start of any other fails."""
        started = []

        def start(name):
            started.append(name)
            if name not in offered:
                raise RuntimeError("unknown template")
        answer = io.BytesIO(json.dumps([{"templateID": n, "public": True} for n in offered] + [{"templateID": "dsh", "public": False}]).encode())
        with mock.patch.dict(catalog.TESTS, {n: lambda n=n: start(n) for n in catalog.TESTS}), mock.patch.object(catalog, "failures", []), \
                mock.patch.dict("os.environ", {"E2B_API_URL": "https://api.example.org/e2b/", "E2B_API_KEY": "key"}), \
                mock.patch.object(catalog.urllib.request, "urlopen", return_value=answer) as opened, contextlib.redirect_stdout(io.StringIO()):
            code = catalog.main(named)
        if opened.called:
            self.assertEqual(opened.call_args.args[0].full_url, "https://api.example.org/e2b/templates")
        return code, started

    def test_dsh_is_left_out_only_where_it_is_not_offered_and_not_named(self):
        every = list(catalog.TESTS)
        without = [n for n in every if n != "dsh"]
        self.assertEqual(self.run_it([], without), (0, without))
        self.assertEqual(self.run_it([], every), (0, every))
        self.assertEqual(self.run_it(["dsh"], without), (1, ["dsh"]))
        self.assertEqual(self.run_it([], [n for n in without if n != "node"]), (1, without))


if __name__ == "__main__":
    unittest.main()
