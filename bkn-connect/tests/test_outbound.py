# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""Which addresses requests may go to, and that they go to the address that was checked."""

import datetime
import json
import socket
import ssl
import subprocess
import sys
import threading
import time
from ipaddress import ip_address
from pathlib import Path

import httpx
import pytest
from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec

from app import outbound
from app.oauth import discovery
from app.outbound import Internal, Outbound, OutboundError
from app.resource_types import RESOURCE_TYPES

PUBLIC = "203.0.113.7"
INTERNAL = Internal.parse("bkn-safe, *.cluster.local, *.svc, 10.43.0.0/16")


def names(**known):
    """A resolver. A value: addresses, or (full name, addresses)."""

    def resolve(host, port, **_):
        found = known.get(host.replace(".", "_").replace("-", "_"), [host])
        full, addresses = found if isinstance(found, tuple) else ("", found)
        try:
            [ip_address(address.partition("%")[0]) for address in addresses]
        except ValueError:
            raise socket.gaierror from None
        return [(socket.AF_INET, socket.SOCK_STREAM, 6, full, (address, port)) for address in addresses]

    return resolve


def ask(url, resolve=None, handler=None, **how):
    sent = []

    def answer(request):
        sent.append(request)
        return handler(request) if handler else httpx.Response(200, json={"ok": True})

    client = Outbound(INTERNAL, resolve or names(), httpx.MockTransport(answer))
    return client.send("GET", url, **{"verify": True, **how}), sent


def refused(url, resolve=None, handler=None, **how):
    with pytest.raises(OutboundError) as problem:
        ask(url, resolve, handler, **how)
    return problem.value.reason


@pytest.mark.parametrize(
    "address",
    [
        "127.0.0.1",
        "127.8.8.8",
        "0.0.0.0",
        "169.254.169.254",
        "100.100.100.200",
        "168.63.129.16",
        "224.0.0.1",
        "255.255.255.255",
        "10.43.0.10",
        "::1",
        "::",
        "::ffff:127.0.0.1",
        "::ffff:10.43.0.10",
        "fe80::1",
        "fe80::1%en0",
        "fd00:ec2::254",
    ],
)
def test_addresses_that_are_refused(address):
    known = names(ticket_example_com=[PUBLIC, address])
    # One of several is enough: which one is used would be chance.
    assert refused("https://ticket.example.com/mcp", known) == outbound.ADDRESS_NOT_ALLOWED
    literal = f"[{address}]" if ":" in address else address
    if "%" not in address:
        assert refused(f"https://{literal}/mcp") == outbound.ADDRESS_NOT_ALLOWED


@pytest.mark.parametrize("address", [PUBLIC, "10.0.0.5", "192.168.1.5", "172.16.0.5", "2001:db8:1::5"])
def test_other_addresses_are_allowed_private_ones_too(address):
    answer, (request,) = ask("https://ticket.example.com/mcp", names(ticket_example_com=[address]))
    assert answer.status == 200 and answer.object() == {"ok": True}
    assert request.url.host == address


def test_the_platforms_own_services_are_refused():
    full = ("bkn-safe.openbkn.svc.cluster.local", [PUBLIC])
    for url, known in (
        ("http://bkn-safe:3000/", names(bkn_safe=[PUBLIC])),
        ("http://BKN-Safe./", names(bkn_safe=[PUBLIC], bkn_safe_=[PUBLIC])),
        ("http://hydra.openbkn.svc/", names(hydra_openbkn_svc=[PUBLIC])),
        ("http://hydra.openbkn/", names(hydra_openbkn=full)),
        ("https://harmless.example.com/", names(harmless_example_com=full)),
    ):
        assert refused(url, known) == outbound.ADDRESS_NOT_ALLOWED
    ask("https://bkn-safe.example.com/", names(bkn_safe_example_com=[PUBLIC]))


def test_what_is_not_an_http_address():
    for url in ("ftp://example.com/", "file:///etc/passwd", "gopher://x/", "//example.com", "https://", "x"):
        assert refused(url) in (outbound.ADDRESS_NOT_ALLOWED, outbound.UNREACHABLE), url


def test_the_name_is_resolved_once():
    """The second answer of the resolver would be this machine."""
    answers = iter([[PUBLIC], ["127.0.0.1"]])

    def resolve(host, port, **_):
        return [(socket.AF_INET, socket.SOCK_STREAM, 6, "", (next(answers)[0], port))]

    _, (request,) = ask("https://ticket.example.com:8443/mcp?a=1", resolve)
    assert str(request.url) == f"https://{PUBLIC}:8443/mcp?a=1"
    assert request.headers["host"] == "ticket.example.com:8443"
    assert request.extensions["sni_hostname"] == "ticket.example.com"


def test_redirects_are_not_followed():
    answer, sent = ask(
        f"https://{PUBLIC}/", handler=lambda _: httpx.Response(302, headers={"Location": "http://127.0.0.1/"})
    )
    assert answer.status == 302 and len(sent) == 1


def test_the_next_address_is_tried_when_one_cannot_be_reached():
    known = names(ticket_example_com=["10.0.0.5", "10.0.0.6"])

    def second(request):
        if request.url.host == "10.0.0.5":
            raise httpx.ConnectError("no")
        return httpx.Response(204)

    answer, sent = ask("https://ticket.example.com/", known, second)
    assert answer.status == 204 and len(sent) == 2

    def broken(request):
        raise httpx.ReadError("the request may have been processed")

    assert refused("https://ticket.example.com/", known, broken) == outbound.UNREACHABLE


def test_names_without_an_address():
    assert refused("https://nowhere.example.com/") == outbound.UNREACHABLE


def test_answers_that_are_too_large():
    large = httpx.Response(200, content=b"x" * (outbound.MAX_BYTES + 1))
    assert refused(f"https://{PUBLIC}/", handler=lambda _: large) == outbound.UNUSABLE_ANSWER


def test_what_is_not_a_json_object():
    for body in (b"", b"<html>", b"[1]", b"\xff"):
        answer, _ = ask(f"https://{PUBLIC}/", handler=lambda _, b=body: httpx.Response(200, content=b))
        assert answer.object() is None


def test_the_setting():
    assert Internal.parse("") == Internal()
    assert INTERNAL.named("a.b.cluster.local") and not INTERNAL.named("cluster.local.example.com")
    for wrong in ("http://bkn-safe", "bkn safe", "10.43.0.1/16", "*.", "a.*"):
        with pytest.raises(ValueError):
            Internal.parse(wrong)


# -- with real connections --------------------------------------------------------------------------------


class Loopback(Outbound):
    """The servers of these tests are on this machine."""

    def _allowed(self, address):
        return True


@pytest.fixture
def certificate(tmp_path):
    """Of ``ticket.example.com``, signed by itself."""
    key = ec.generate_private_key(ec.SECP256R1())
    name = x509.Name([x509.NameAttribute(x509.NameOID.COMMON_NAME, "ticket.example.com")])
    now = datetime.datetime.now(datetime.UTC)
    signed = (
        x509.CertificateBuilder()
        .subject_name(name)
        .issuer_name(name)
        .public_key(key.public_key())
        .serial_number(1)
        .not_valid_before(now - datetime.timedelta(days=1))
        .not_valid_after(now + datetime.timedelta(days=1))
        .add_extension(x509.SubjectAlternativeName([x509.DNSName("ticket.example.com")]), False)
        .add_extension(x509.BasicConstraints(ca=True, path_length=None), True)
        .sign(key, hashes.SHA256())
    )
    pem, private = tmp_path / "cert.pem", tmp_path / "key.pem"
    pem.write_bytes(signed.public_bytes(serialization.Encoding.PEM))
    private.write_bytes(
        key.private_bytes(
            serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8, serialization.NoEncryption()
        )
    )
    return pem, private


@pytest.fixture
def server():
    """Starts something that handles one connection after the other. Returns its port."""
    listeners = []

    def start(handle):
        listener = socket.create_server(("127.0.0.1", 0))
        listeners.append(listener)

        def serve():
            while True:
                try:
                    peer, _ = listener.accept()
                except OSError:
                    return
                with peer:
                    try:
                        handle(peer)
                    except OSError:
                        pass

        threading.Thread(target=serve, daemon=True).start()
        return listener.getsockname()[1]

    yield start
    for listener in listeners:
        listener.close()


def test_the_certificate_is_checked_for_the_name(server, certificate, monkeypatch):
    pem, private = certificate
    context = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    context.load_cert_chain(pem, private)
    asked_for = []
    context.sni_callback = lambda _, name, __: asked_for.append(name)

    def handle(peer):
        with context.wrap_socket(peer, server_side=True) as secure:
            secure.recv(4096)
            secure.sendall(b"HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")

    port = server(handle)
    known = names(ticket_example_com=["127.0.0.1"], other_example_com=["127.0.0.1"])

    def reached(host, verify):
        try:
            return Loopback(Internal(), known).send("GET", f"https://{host}:{port}/", verify=verify).status
        except OutboundError as exc:
            return exc.reason

    assert reached("ticket.example.com", True) == outbound.CERTIFICATE_INVALID
    assert reached("ticket.example.com", False) == 200
    monkeypatch.setenv("SSL_CERT_FILE", str(pem))
    assert reached("ticket.example.com", True) == 200
    assert reached("other.example.com", True) == outbound.CERTIFICATE_INVALID
    assert asked_for == ["ticket.example.com"] * 3 + ["other.example.com"]


def test_nothing_is_sent_when_the_name_took_too_long(monkeypatch):
    monkeypatch.setattr(outbound, "DEADLINE", 0.05)
    sent = []

    def slowly(*args, **more):
        time.sleep(0.1)
        return names()(*args, **more)

    with pytest.raises(OutboundError, match=outbound.UNREACHABLE):
        ask(f"https://{PUBLIC}/", slowly, sent.append)
    assert not sent


def test_a_server_cannot_keep_a_request_waiting(server, monkeypatch):
    monkeypatch.setattr(outbound, "DEADLINE", 0.3)
    done = threading.Event()

    def trickle(peer):
        peer.recv(4096)
        peer.sendall(b"HTTP/1.1 200 OK\r\nX: ")
        while not done.wait(0.05):
            peer.sendall(b"x")

    url = f"http://ticket.example.com:{server(trickle)}/"
    try:
        with pytest.raises(OutboundError, match=outbound.UNREACHABLE):
            Loopback(Internal(), names(ticket_example_com=["127.0.0.1"])).send("GET", url, verify=True)
    finally:
        done.set()


def test_an_event_stream_is_not_read(server):
    done = threading.Event()

    def stream(peer):
        peer.recv(4096)
        peer.sendall(b"HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\ndata: 1\n\n")
        done.wait(5)

    url = f"http://ticket.example.com:{server(stream)}/"
    client = Loopback(Internal(), names(ticket_example_com=["127.0.0.1"]))
    answer = client.send("POST", url, verify=True, json={}, read=False)
    done.set()
    assert (answer.status, answer.body) == (200, b"")
    assert answer.headers["content-type"] == "text/event-stream"


def test_the_mock_provider_as_a_process(certificate):
    """The way other services use it, asked by what they will be asked by."""
    pem, private = certificate
    with socket.create_server(("127.0.0.1", 0)) as free:
        port = free.getsockname()[1]
    address = f"https://ticket.example.com:{port}"
    command = [sys.executable, "-m", "tests.mock_provider", "--address", address, "--port", str(port)]
    command += ["--cert", str(pem), "--key", str(private)]
    client = Loopback(Internal(), names(ticket_example_com=["127.0.0.1"]))
    with subprocess.Popen(
        command, cwd=Path(__file__).parents[1], stdout=subprocess.PIPE, text=True
    ) as process:
        try:
            assert address in process.stdout.readline()
            probe = RESOURCE_TYPES["mcp"].probe
            resource = discovery.resource_of(client, f"{address}/mcp", probe, False)
            assert resource.authorization_servers == (f"{address}/idp",)
            server = discovery.server_of(client, f"{address}/idp", False)
            assert server.token_endpoint == f"{address}/idp/token"
            told = client.send("PUT", f"{address}/control", verify=False, json={"mcp_answer": [403, {}]})
            assert json.loads(told.body)["options"]["mcp_answer"] == [403, {}]
            assert client.send("POST", f"{address}/mcp", verify=False, json={}).status == 403
        finally:
            process.terminate()
