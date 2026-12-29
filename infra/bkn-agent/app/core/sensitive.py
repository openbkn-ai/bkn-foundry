# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Recognizing what must not be stored: credentials, and personal numbers."""

import json
import re
from typing import Any

from app.commons.i18n.zh_cn import clause_ends, secret_is, secret_words

_CREDENTIAL = re.compile(
    r"(?i)\bbearer\s+[a-z0-9._~+/=-]{8,}"
    r"|\b(?:bak|bex|ory_at|ory_rt|ghp|gho|xox[abp])_[a-z0-9_.-]{6,}"
    r"|\bsk-[a-z0-9_-]{8,}"
    r"|\bAKIA[0-9A-Z]{12,}"
    r"|\beyJ[a-z0-9_-]{10,}\.[a-z0-9_-]{10,}"
    r"|-----BEGIN [A-Z ]*PRIVATE KEY"
    # A named secret with a value, in either language.
    r"|\btoken\s*[:=]\s*[a-z0-9._~+/=-]{8,}"
    rf"|(?:password|passwd|pwd|secret|api[_ -]?key|access[_ -]?token|{secret_words})"
    rf"\s*(?:\bis\b|[:=]|{secret_is})\s*[^\s,;{clause_ends}]{{4,}}"
)
# Mainland identity card and mobile numbers.
_PERSONAL = re.compile(r"(?<!\d)(?:\d{17}[\dXx]|(?:\+?86[- ]?)?1[3-9]\d{9})(?!\d)")


def holds_credential(value: Any) -> bool:
    text = value if isinstance(value, str) else json.dumps(value, ensure_ascii=False, default=str)
    return bool(_CREDENTIAL.search(text))


def holds_personal_number(text: str) -> bool:
    return bool(_PERSONAL.search(text))
