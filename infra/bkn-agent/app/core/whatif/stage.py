"""What every what-if stage runs with: the model, the stage's prompt, its
limits, who it reads and runs as, and where its progress goes."""

from __future__ import annotations

from dataclasses import dataclass, field
from typing import Any, Callable

from app.core.whatif.compute import Caller


class StageFailed(Exception):
    """A stage that ended without what it was for, worded for the person."""


@dataclass
class Progress:
    """What a stage has got to, as the page shows it. Each change is published;
    the run keeps the latest and stores it now and then."""

    publish: Callable[[dict], None] = lambda state: None
    state: dict = field(default_factory=dict)

    def set(self, **fields: Any) -> None:
        self.state.update(fields)
        self.publish(self.state)


@dataclass
class Stage:
    model_name: str
    system: str
    max_steps: int
    max_output_tokens: int
    caller: Caller
    progress: Progress = field(default_factory=Progress)
