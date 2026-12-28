# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Distinguish user turns from server-generated instructions in model requests."""

from langchain_core.messages import HumanMessage

_CONTROL_KEY = "bkn_internal_instruction"


def internal_instruction(content: str) -> HumanMessage:
    # response_metadata is local message metadata, not provider tool arguments.
    # The server constructs user messages from content only.
    return HumanMessage(content=content, response_metadata={_CONTROL_KEY: True})


def is_user_message(message) -> bool:
    return isinstance(message, HumanMessage) and not message.response_metadata.get(_CONTROL_KEY)
