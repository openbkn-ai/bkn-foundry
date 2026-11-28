"""Offline regression checks for API documentation drift.

Run: python -m unittest discover -s docs/api/tools -p 'test_*.py' -v
Requires PyYAML, like api_contract_diff.py; no service startup or network calls.
"""
import ast
import json
import re
import unittest
from pathlib import Path

import yaml

ROOT = Path(__file__).resolve().parents[3]
API = ROOT / 'docs/api'
METHODS = {'get', 'post', 'put', 'patch', 'delete', 'head', 'options'}


def load(path):
    return yaml.safe_load((API / path).read_text())


def documented_routes(module):
    routes = set()
    for path in (API / module).glob('*.yaml'):
        for route, item in yaml.safe_load(path.read_text())['paths'].items():
            routes.update((method, route) for method in item if method in METHODS)
    return routes


def python_routes(folder):
    routes = set()
    for path in folder.glob('*.py'):
        if path.name == 'private_route.py':
            continue
        for node in ast.walk(ast.parse(path.read_text())):
            if not isinstance(node, (ast.FunctionDef, ast.AsyncFunctionDef)):
                continue
            for decorator in node.decorator_list:
                if not isinstance(decorator, ast.Call) or not isinstance(decorator.func, ast.Attribute):
                    continue
                if decorator.func.attr not in METHODS or not decorator.args:
                    continue
                if any(k.arg == 'include_in_schema' and isinstance(k.value, ast.Constant)
                       and k.value.value is False for k in decorator.keywords):
                    continue
                routes.add((decorator.func.attr, decorator.args[0].value))
    return routes


class DocumentationContracts(unittest.TestCase):
    def test_trace_title_matches_swag_source(self):
        source = (ROOT / 'bkn-trace/agent-observability/main.go').read_text()
        title = re.search(r'^//\s*@title\s+(.+)$', source, re.MULTILINE)
        self.assertIsNotNone(title)
        spec = load('agent-observability/agent-observability.yaml')
        native = json.loads((ROOT / 'bkn-trace/agent-observability/docs/swagger/swagger.json').read_text())
        self.assertEqual(spec['info']['title'], title.group(1).strip())
        self.assertEqual(spec['info']['title'], native['info']['title'])

    def test_agent_title_matches_fastapi_source(self):
        source = ROOT / 'infra/bkn-agent/app/main.py'
        tree = ast.parse(source.read_text())
        apps = [node for node in ast.walk(tree) if isinstance(node, ast.Call)
                and isinstance(node.func, ast.Name) and node.func.id == 'FastAPI']
        self.assertEqual(len(apps), 1)
        title = next(keyword.value for keyword in apps[0].keywords if keyword.arg == 'title')
        self.assertIsInstance(title, ast.Constant)
        self.assertEqual(load('bkn-agent/bkn-agent.yaml')['info']['title'], title.value)

    def test_model_factory_public_routes(self):
        for module in ('mf-model-manager', 'mf-model-api'):
            with self.subTest(module=module):
                self.assertEqual(python_routes(ROOT / 'infra' / module / 'app/routers'),
                                 documented_routes(module))

    def test_capabilities_lab_routes(self):
        source = (ROOT / 'adp/execution-factory/operator-integration/server/'
                  'capabilitieslab/handler/capabilities.go').read_text()
        expected = set()
        for group, method, path in re.findall(
                r'(group|cap)\.(GET|POST|PUT|PATCH|DELETE)\("([^"]*)", h\.', source):
            path = ('/capabilities/:id' if group == 'cap' else '') + path
            expected.add((method.lower(), re.sub(r':(\w+)', r'{\1}', path)))
        spec = load('execution-factory/capabilities-lab.yaml')
        actual = {(m, p) for p, item in spec['paths'].items() for m in item}
        self.assertEqual(expected, actual)

    def test_retired_producer_outbox_is_not_documented(self):
        for module in ('bkn', 'ontology-query'):
            for method, route in documented_routes(module):
                self.assertNotIn('/trace/outbox', route)

    def test_object_detail_omission(self):
        source = (ROOT / 'adp/bkn/bkn-backend/server/interfaces/object_type.go').read_text()
        self.assertIn('json:"data_properties,omitempty"', source)
        schema = load('bkn/object-type.yaml')['components']['schemas']['ObjectTypeDetail']
        self.assertNotIn('data_properties', schema['required'])

    def test_retired_service_local_audit_is_not_documented(self):
        for module in ('bkn', 'vega', 'execution-factory', 'mf-model-manager'):
            for method, route in documented_routes(module):
                self.assertNotIn('/operation-audits', route)


if __name__ == '__main__':
    unittest.main()
