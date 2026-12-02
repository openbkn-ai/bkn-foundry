# Copyright openbkn.ai
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What the what-if loop tells as a reply streams: the output tokens the AI has written."""

import asyncio
import time

from langchain_core.messages import AIMessageChunk

from app.core.whatif import loop
from app.core.whatif.loop import Hooks


class Replies:
    """A model that streams the replies it is given, one per call."""

    def __init__(self, *replies):
        self.replies = list(replies)

    def astream(self, messages):
        chunks = self.replies.pop(0)

        async def stream():
            for chunk in chunks:
                yield chunk

        return stream()


def thinking(text):
    return AIMessageChunk(content="", additional_kwargs={"reasoning_content": text})


def usage(output):
    return AIMessageChunk(content="", usage_metadata={"input_tokens": 50, "output_tokens": output, "total_tokens": 50 + output})


def test_tokens_count_a_chunk_each_until_the_gateway_counts_them_and_add_up_across_replies():
    seen = []
    hooks = Hooks(on_tokens=seen.append)
    model = Replies(
        [thinking("想"), thinking("一想"), AIMessageChunk(content="好"), usage(7)],
        # The gateway counts nothing for this one: its chunks are what it wrote.
        [AIMessageChunk(content="再"), AIMessageChunk(content="来")],
    )
    for _ in range(2):
        asyncio.run(loop._stream(model, [], {}, hooks, [time.monotonic()]))
    # A token a chunk while it streams; the gateway's 7 once the reply is done; then on from there.
    assert seen == [1, 2, 3, 7, 8, 9, 9]
    assert hooks.tokens == 9
