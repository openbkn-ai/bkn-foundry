# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Thinking for the first model call of a question only (x-bkn-agent-thinking-mode: first).

The first call decides what the question needs: ask the user something, hand it to a tool, or
read data and answer. A reasoning model keeps to its instructions there when it thinks, and
without thinking it does not reliably (DeepSeek V4 Flash answered from memory, or started
nothing it said it started). The calls after it read data and write the answer, where thinking
cost minutes a question. So the first goes to a model with thinking on, the rest to the one the
agent was built with (thinking off).
"""

from langchain.agents.middleware import AgentMiddleware
from langchain_core.messages import AIMessage

from app.core.turn_messages import is_user_message


def is_first_call(messages) -> bool:
    """No reply of the model since the user's latest message."""
    for message in reversed(messages):
        if isinstance(message, AIMessage):
            return False
        if is_user_message(message):
            return True
    return True


class FirstCallThinking(AgentMiddleware):
    """Sends the first model call of each question to `thinking_model`. It goes outermost, so
    it sees the conversation before other middleware adds notes to the request."""

    def __init__(self, thinking_model):
        super().__init__()
        self.thinking_model = thinking_model

    def _request(self, request):
        if is_first_call(request.messages):
            return request.override(model=self.thinking_model)
        return request

    def wrap_model_call(self, request, handler):
        return handler(self._request(request))

    async def awrap_model_call(self, request, handler):
        return await handler(self._request(request))
