import pytest

from app import evidence
from app.evidence_kafka import PublishResult


class AcceptedPublisher:
    def __init__(self):
        self.events = []

    def try_publish(self, event):
        self.events.append(event)
        return PublishResult("accepted", event_id=event["event_id"])


@pytest.fixture(autouse=True)
def accepted_evidence_publisher(monkeypatch):
    publisher = AcceptedPublisher()
    monkeypatch.setattr(evidence, "_publisher", publisher, raising=False)
    return publisher


@pytest.fixture
def professional_edition():
    """A licensed Professional distribution, registered through the same
    extension socket an `openbkn.ee` entry point uses. Yields a switch that
    sets what the licence check answers."""
    from app import extension

    state = {"licensed": True}

    async def unused(*args):
        raise AssertionError("no paid mount is loaded here")

    extension.reset()
    extension.Registry().set_professional_mounts(
        extension.ProfessionalMounts(
            licensed=lambda: state["licensed"],
            load_toolbox_tools=unused,
            load_mcp_tools=unused,
            load_skills=unused,
            skill_reader_tool=lambda account_id, account_type: None,
        )
    )
    yield lambda licensed: state.update(licensed=licensed)
    extension.reset()
