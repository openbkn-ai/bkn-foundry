# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Turns in which an assistant of the page on screen does the work.

The assistant of a project, of the app builder or of an analysis runs in its page, where the
user sees and confirms what it does. ask_agent hands it the request and the page sends its
answer back. That answer is the turn's answer: the model is not called again to repeat it.
"""

import uuid

from langchain.agents.middleware import AgentMiddleware, hook_config
from langchain_core.messages import AIMessage, ToolMessage

from app.core.turn_messages import is_user_message

TOOL = "ask_agent"


class PageAgents(AgentMiddleware):
    def __init__(self, addressed: str | None = None):
        super().__init__()
        # The assistant the user wrote to: it gets the message without a model in between.
        self.addressed = addressed

    @hook_config(can_jump_to=["tools", "end"])
    async def abefore_model(self, state, runtime):
        messages = state["messages"]
        if self.addressed and is_user_message(messages[-1]):
            call = {"name": TOOL, "id": f"call-{uuid.uuid4().hex}", "args": {
                "agent": self.addressed, "request": messages[-1].content,
            }}
            return {"messages": [AIMessage(content="", tool_calls=[call])], "jump_to": "tools"}
        answers: list[str] = []
        for message in reversed(messages):
            if not isinstance(message, ToolMessage):
                break
            if message.name == TOOL and message.artifact:
                answers.insert(0, message.artifact)
        if not answers:
            return None
        return {"messages": [AIMessage(content="\n\n".join(answers), id=str(uuid.uuid4()))], "jump_to": "end"}


def outcome(action: dict, ok: bool, answer: str, error: str | None) -> dict:
    """What the call returns: to the model as content, and as artifact when it ends the turn."""
    if not ok:
        return {"ok": False, "content": f"The assistant of the page could not do this: {error or 'no reason given'}"}
    if not answer:
        return {"ok": True, "content": "Done; the page shows it."}
    if action.get("more_to_do"):
        return {"ok": True, "content": f"The user has read its answer; do not repeat it:\n{answer}"}
    return {"ok": True, "content": "Answered; the answer follows.", "artifact": answer}
