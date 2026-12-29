# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The assistant's words in the languages of its users. The English text stands in the code and
is the key of the catalogues; what a catalogue lacks is said in English."""
from typing import Any

from app.assistant.i18n import zh_cn


def tr(message: str, **values: Any) -> tuple[str, str]:
    """The message in Chinese and in English, with the values filled in. A list is joined as the
    language does it, and another message of this function is put in in the same language."""
    return _fill(zh_cn.MESSAGES.get(message, message), values, 0), _fill(message, values, 1)


def _fill(message: str, values: dict[str, Any], language: int) -> str:
    def said(value: Any) -> Any:
        if isinstance(value, tuple):
            return value[language]
        if isinstance(value, list):
            return (zh_cn.LIST_SEPARATOR, ", ")[language].join(str(said(one)) for one in value)
        return value

    return message.format(**{name: said(value) for name, value in values.items()}) if values else message
