# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Answers a model left unfinished.

A model reply without tool calls ends the run, so a reply cut short reaches the
user as the answer: a sentence broken off mid-word, a tool call some models
(DeepSeek V4) write into the text as DSML markup while reporting a normal stop, or
a tool call whose arguments do not parse, which never runs. A tool call the output limit
stops does parse, for LangChain closes what is open: it would run with half of its arguments.
Such a reply is sent back, up to twice, with a request to finish; each final reply's
finish reason is logged, so a cut-off that matches no sign can be traced. A reply
that still carries the markup or a call that does not parse after that is left empty
for the closing call to answer: the text before either only announces the call.

A reply whose stream the model service breaks off is asked for once more, whole.
"""

import logging
import re

from langchain.agents.middleware import AgentMiddleware
from langchain_core.messages import AIMessage

from app.core.turn_messages import internal_instruction
from langchain_core.messages.ai import add_usage

logger = logging.getLogger(__name__)

# The start of a tool call DeepSeek writes into the text instead of tool_calls:
# "DSML" and a full-width bar (｜), escaped so the source stays ASCII.
DSML_MARKER = "DSML\uff5c"

CONTINUE = (
    "Your previous reply was cut off before it was finished. Call the tools you still need,"
    " or give your complete answer from the beginning: only your next reply is shown."
)
CALL_AGAIN = (
    "The arguments of your tool call were not valid JSON, so it did not run. Call the tool"
    " again with valid JSON arguments, or give your complete answer: only your next reply is shown."
)
CUT_CALL = (
    "Your reply reached the output limit while you were writing a tool call, so nothing of it ran."
    " Put less into it: make several calls, one after the other, with a part each. If that cannot be"
    " done, tell the user that it is too much for one call; no other limit was reached."
)
# A reply the output limit stopped would stop there again if written the same way.
SHORTER = " It reached the output limit, so write it shorter, to fit."

# A final reply this short and ending this way may have been cut off with a normal stop.
_SHORT = 200
# Its ends, full-width ones escaped: 。！？ ） 」』 ：
_ENDINGS = tuple("\u3002\uff01\uff1f.!?\uff09)\u300d\u300f|*`>:\uff1a")


def _text(content) -> str:
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "".join(
            block.get("text", "") if isinstance(block, dict) else str(block) for block in content
        )
    return str(content or "")


def unfinished(message) -> str | None:
    """Why a final reply was cut short, or None for a finished one or a tool call."""
    if not isinstance(message, AIMessage):
        return None
    if (message.response_metadata or {}).get("finish_reason") == "length":
        return "cut_call" if message.tool_calls or message.invalid_tool_calls else "length"
    if message.tool_calls:
        return None
    if message.invalid_tool_calls:
        return "invalid_tool_call"
    if DSML_MARKER in _text(message.content):
        return "dsml"
    return None


def _markup_start(text: str) -> int:
    """Where a tool call written as text starts, or -1."""
    cut = text.find(DSML_MARKER)
    if cut < 0:
        return -1
    # The marker opens with a "<" and a run of full-width bars right before it; a "<" further
    # back is the answer's own.
    start = cut
    while start > 0 and text[start - 1] == "\uff5c":
        start -= 1
    if start > 0 and text[start - 1] == "<":
        start -= 1
    return start


def _without_markup(message: AIMessage) -> AIMessage:
    """The reply up to a tool call written as text: the markup is not an answer."""
    text = _text(message.content)
    start = _markup_start(text)
    if start < 0:
        return message
    return message.model_copy(update={"content": text[:start].rstrip()})


def _without_invalid_calls(message: AIMessage) -> AIMessage:
    """The reply without calls that do not parse, or that were cut. They never run, and the
    provider refuses a history holding a call without its result."""
    cut = unfinished(message) == "cut_call"
    if not message.invalid_tool_calls and not cut:
        return message
    extra = {k: v for k, v in message.additional_kwargs.items() if k != "tool_calls"}
    kept = {} if not cut else {"tool_calls": []}
    return message.model_copy(update={"invalid_tool_calls": [], "additional_kwargs": extra, **kept})


# What may be the start of the markup, at the end of text still streaming.
_OPENING = re.compile("<?\uff5c*(?:D(?:S(?:M(?:L)?)?)?)?\\Z")


class StreamedText:
    """One reply's text as it streams, held back where the markup may be starting, so a
    marker split across chunks is never shown."""

    def __init__(self):
        self.text = ""
        self.cut = False
        self._sent = 0

    def feed(self, chunk: str) -> str:
        """The part of the text that can be shown now."""
        if self.cut:
            return ""
        self.text += chunk
        start = _markup_start(self.text)
        if start >= 0:
            self.cut = True
            self.text = self.text[:start].rstrip()
            return self.end()
        return self._send(_OPENING.search(self.text).start())

    def end(self) -> str:
        """What was held back, once no more text follows."""
        return self._send(len(self.text))

    def _send(self, end: int) -> str:
        part = self.text[self._sent:end]
        self._sent = max(self._sent, end)
        return part


def _counted(response, spent):
    """The response with the usage of the replies sent back added to its last message.
    Those replies never reach the state, and the run's usage is read from the state."""
    if spent is None or not response.result or not isinstance(response.result[-1], AIMessage):
        return response
    last = response.result[-1]
    response.result[-1] = last.model_copy(update={"usage_metadata": add_usage(spent, last.usage_metadata)})
    return response


async def _reply(request, handler):
    """The model's reply. When its stream breaks off, everything the run did so far would be lost
    with it, and streaming the same reply again may break at the same place: some services check a
    call's arguments only once they are written. So it is asked for once more, not streamed."""
    from app.core.public_chat import classify_failure

    try:
        return await handler(request)
    except Exception as exc:
        if classify_failure(exc)[0] != "BknAgent.Model.Unavailable":
            raise
        logger.warning("[BknAgent] the model service failed (%s); asking for the whole reply", type(exc).__name__)
        whole = request.model.model_copy(update={"streaming": False, "disable_streaming": True})
        return await handler(request.override(model=whole))


class UnfinishedAnswer(AgentMiddleware):
    """Asks the model to finish a final reply that was cut short."""

    def __init__(self, retries: int = 2):
        super().__init__()
        self.retries = retries

    async def awrap_model_call(self, request, handler):
        response = await _reply(request, handler)
        spent = None
        for attempt in range(self.retries + 1):
            if response.structured_response is not None or not response.result:
                return _counted(response, spent)
            last = response.result[-1]
            if not isinstance(last, AIMessage):
                return _counted(response, spent)
            reason = unfinished(last)
            if last.tool_calls and reason is None:
                # The calls that parse run; one beside them that does not would stay unanswered.
                response.result[-1] = _without_invalid_calls(last)
                return _counted(response, spent)
            finish = (last.response_metadata or {}).get("finish_reason")
            text = _text(last.content).rstrip()
            # Logged to trace cut-offs that match no sign: an odd finish, or a short reply
            # that does not read as ended. Neither is retried on its own.
            if finish not in ("stop", None) or (len(text) < _SHORT and not text.endswith(_ENDINGS)):
                logger.warning(
                    "[BknAgent] final reply finish_reason=%s chars=%d tail=%r",
                    finish,
                    len(text),
                    text[-40:],
                )
            if reason is None or attempt == self.retries:
                # Asked enough, and the call still never ran: what came before it
                # ("let me check") is no answer, so the closing call gives one.
                if reason == "cut_call" or last.invalid_tool_calls or DSML_MARKER in _text(last.content):
                    response.result[-1] = _without_invalid_calls(last).model_copy(update={"content": ""})
                return _counted(response, spent)
            logger.warning("[BknAgent] final reply cut short (%s); asking the model to finish", reason)
            if last.usage_metadata:
                spent = add_usage(spent, last.usage_metadata)
            if reason in ("invalid_tool_call", "cut_call"):
                ask = CALL_AGAIN if reason == "invalid_tool_call" else CUT_CALL
            else:
                ask = CONTINUE + (SHORTER if reason == "length" else "")
            said = _without_markup(_without_invalid_calls(last))
            echo = [said] if _text(said.content) else []
            response = await _reply(
                request.override(messages=[*request.messages, *echo, internal_instruction(ask)]), handler
            )
        return _counted(response, spent)
