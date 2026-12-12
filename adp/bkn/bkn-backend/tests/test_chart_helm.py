# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Check the rendered chart: the snapshot configuration consumed by EE's integer parser,
the query cursor Secret and the roles of the workload."""

import os
from pathlib import Path
import re
import subprocess
import tempfile
import unittest


class MetricSnapshotHelmTest(unittest.TestCase):
    chart = Path(__file__).resolve().parents[1] / "helm" / "bkn-backend"
    defaults = {
        "MAX_ROWS": 10000,
        "MAX_ENTRY_BYTES": 16777216,
        "MAX_BYTES": 268435456,
        "MAX_ENTRIES": 128,
        "MAX_ACCOUNT_ENTRIES": 8,
        "TTL_SECONDS": 900,
    }

    def render(self, *arguments):
        return subprocess.run(
            [os.environ.get("HELM_BIN", "helm"), "template", "snapshot-test",
             str(self.chart), "--show-only", "templates/deployment.yaml", *arguments],
            check=True, capture_output=True, text=True,
        ).stdout

    def assert_snapshot_environment(self, rendered, expected):
        values = dict(re.findall(
            r'- name: BKN_METRIC_SNAPSHOT_(\w+)\s+value: "([^"\n]+)"', rendered,
        ))
        self.assertEqual(set(values), set(expected))
        for name, value in values.items():
            with self.subTest(variable=name):
                self.assertRegex(value, r"^[0-9]+$")
                self.assertEqual(int(value, 10), expected[name])

    def test_defaults_are_decimal_integer_strings(self):
        self.assert_snapshot_environment(self.render(), self.defaults)

    def test_large_values_from_yaml_remain_decimal_integer_strings(self):
        with tempfile.TemporaryDirectory() as directory:
            values = Path(directory) / "values.yaml"
            values.write_text(
                "metricResultSnapshot:\n"
                "  maxRows: 100000\n"
                "  maxEntryBytes: 1073741824\n"
                "  maxBytes: 17179869184\n"
                "  maxEntries: 100000\n"
                "  maxAccountEntries: 1000\n"
                "  ttlSeconds: 86400\n", encoding="utf-8",
            )
            self.assert_snapshot_environment(self.render("-f", str(values)), {
                "MAX_ROWS": 100000, "MAX_ENTRY_BYTES": 1073741824,
                "MAX_BYTES": 17179869184, "MAX_ENTRIES": 100000,
                "MAX_ACCOUNT_ENTRIES": 1000, "TTL_SECONDS": 86400,
            })

    def test_multiple_replicas_can_use_an_existing_cursor_secret(self):
        rendered = self.render(
            "--set", "replicaCount=3", "--set", "cursorEncryption.existingSecret=stable-cursor",
        )
        self.assertIn('name: "stable-cursor"', rendered)
        self.assert_snapshot_environment(rendered, self.defaults)

    def test_both_roles_by_default(self):
        rendered = self.render()
        self.assertNotIn("BKN_BACKEND_ROLES", rendered)
        self.assertIn("path: /api/bkn-backend/v1/health", rendered)

    def test_a_query_workload_is_ready_on_the_query_health(self):
        rendered = self.render("--set", "roles=query")
        self.assertRegex(rendered, r'- name: BKN_BACKEND_ROLES\s+value: "query"')
        self.assertIn("path: /api/ontology-query/v1/health", rendered)

    def test_policy_driven_governance_does_not_require_managed_actions(self):
        self.assertNotIn("GOVERNANCE_BASE_URL", self.render())
        rendered = self.render(
            "--set", "actionGovernance.enabled=true,actionGovernance.factsClientID=facts",
            "--set", "actionGovernance.oauthClientID=executor,actionGovernance.oauthClientSecretName=executor-secret",
        )
        self.assertNotIn("GOVERNANCE_MANAGED_ACTIONS", rendered)
        self.assertIn('value: "http://bkn-governance-svc:13023"', rendered)
        self.assertIn('value: "http://bkn-safe-hydra-public:4444/oauth2/token"', rendered)
        self.assertIn('name: "executor-secret"', rendered)
        with self.assertRaises(subprocess.CalledProcessError) as failure:
            self.render("--set", "actionGovernance.enabled=true,actionGovernance.factsClientID=facts")
        self.assertIn("actionGovernance.oauthClientID is required", failure.exception.stderr)


class IngressHelmTest(unittest.TestCase):
    chart = MetricSnapshotHelmTest.chart

    def render(self, *arguments):
        return subprocess.run(
            [os.environ.get("HELM_BIN", "helm"), "template", "ingress-test",
             str(self.chart), "--show-only", "templates/ingress.yaml", *arguments],
            check=True, capture_output=True, text=True,
        ).stdout

    def test_the_proxy_waits_as_long_as_the_server(self):
        # Enabling versioning and publishing index a whole network in one request (#3640).
        rendered = self.render()
        self.assertIn('nginx.ingress.kubernetes.io/proxy-read-timeout: "600"', rendered)
        self.assertIn('nginx.ingress.kubernetes.io/proxy-send-timeout: "600"', rendered)
        rendered = self.render("--set", "config.server.writeTimeOut=900,config.server.readTimeOut=120")
        self.assertIn('nginx.ingress.kubernetes.io/proxy-read-timeout: "900"', rendered)
        self.assertIn('nginx.ingress.kubernetes.io/proxy-send-timeout: "120"', rendered)


if __name__ == "__main__":
    unittest.main()
