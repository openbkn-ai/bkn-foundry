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


def _paid_edition(edition):
    """A licensed distribution of the given tier, registered through the same
    extension socket an `openbkn.ee` entry point uses."""
    from app import extension

    state = {"licensed": True, "edition": edition}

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
            edition=lambda: state["edition"],
        )
    )
    return state


@pytest.fixture
def professional_edition():
    """A licensed Professional distribution. Yields a switch that sets what
    the licence check answers."""
    from app import extension

    state = _paid_edition("professional")
    yield lambda licensed: state.update(licensed=licensed)
    extension.reset()


@pytest.fixture
def enterprise_edition():
    """A licensed Enterprise distribution. Yields its state: `licensed` and
    `edition` (the tier the licence names) may be changed."""
    from app import extension

    yield _paid_edition("enterprise")
    extension.reset()
