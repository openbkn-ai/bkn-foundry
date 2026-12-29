# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

import ast
import string
from pathlib import Path

from app.assistant.i18n import tr
from app.assistant.i18n.zh_cn import MESSAGES, PAGES
from app.assistant.pages import DESTINATIONS

APP = Path(__file__).resolve().parents[1]


def _said() -> set[str]:
    """Every message the code gives to tr."""
    found = set()
    for path in [*(APP / "assistant").rglob("*.py"), *(APP / "routers").glob("*.py")]:
        for node in ast.walk(ast.parse(path.read_text(encoding="utf-8"))):
            if isinstance(node, ast.Call) and isinstance(node.func, ast.Name) and node.func.id == "tr":
                assert isinstance(node.args[0], ast.Constant), f"{path.name}:{node.lineno}: not a plain text"
                message = node.args[0].value
                assert _names(message) == {word.arg for word in node.keywords}, f"{path.name}:{node.lineno}"
                found.add(message)
    return found


def _names(message: str) -> set[str]:
    return {name for _, name, _, _ in string.Formatter().parse(message) if name}


def test_every_message_has_its_chinese_and_no_other_is_kept():
    assert _said() == set(MESSAGES)
    for english, chinese in MESSAGES.items():
        assert _names(english) == _names(chinese), english
    assert set(PAGES) <= set(DESTINATIONS)


def test_values_are_put_in_as_each_language_does_it():
    called = tr("the object type {name}", name="Order")
    assert tr("Put into {called}: {names}", called=called, names=["a", "b"]) == (
        "加入对象类“Order”：a、b", "Put into the object type Order: a, b"
    )
    assert tr("a text no catalogue has") == ("a text no catalogue has", "a text no catalogue has")
