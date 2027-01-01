# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

import pytest

from app import config, crypto
from app.outbound import Internal


def test_defaults(environ):
    settings = config.load(environ)
    assert settings.database.render_as_string() == "mysql+pymysql://root:***@db:3306/openbkn?charset=utf8mb4"
    assert (settings.host, settings.port, settings.log_level) == ("0.0.0.0", 8080, "INFO")
    assert settings.public_url is None and settings.studio_url is None
    assert list(settings.service_keys) == ["agent-operator-integration"]


def test_settings_do_not_print_secrets(environ, keys_dir):
    shown = repr(config.load(environ))
    assert environ["RDSPASS"] not in shown
    assert (keys_dir / "agent-operator-integration").read_text().strip() not in shown


def test_a_service_can_have_two_keys(environ, keys_dir):
    (keys_dir / "agent-operator-integration").write_text(f"{'n' * 32},{'o' * 32}\n")
    assert config.load(environ).service_keys["agent-operator-integration"] == ("n" * 32, "o" * 32)


def test_files_kubernetes_adds_to_a_mounted_secret_are_ignored(environ, keys_dir):
    (keys_dir / "..2026_12_31").mkdir()
    (keys_dir / "..data").symlink_to(keys_dir / "..2026_12_31")
    assert list(config.load(environ).service_keys) == ["agent-operator-integration"]


def test_start_is_refused_and_says_what_is_missing(environ, keys_dir):
    for name in ("CONNECT_KEYS_DIR", "RDSHOST", "RDSUSER"):
        with pytest.raises(config.ConfigError, match=f"{name} is not set"):
            config.load({**environ, name: " "})

    (keys_dir / "agent-operator-integration").unlink()
    with pytest.raises(config.ConfigError, match="no service key is configured"):
        config.load(environ)
    (keys_dir / "secret-keys").unlink()
    with pytest.raises(config.ConfigError, match="the encryption keys are missing"):
        config.load(environ)


@pytest.mark.parametrize("keys", ["", "short", f"{'a' * 32},short"])
def test_weak_service_keys_are_refused(environ, keys_dir, keys):
    (keys_dir / "agent-operator-integration").write_text(keys)
    with pytest.raises(config.ConfigError, match="at least 32 characters"):
        config.load(environ)


def test_a_key_with_a_wrong_id_is_refused(environ, keys_dir):
    (keys_dir / "secret-keys").write_text("k1:" + crypto.new_key_entry().split(":")[1])
    with pytest.raises(config.ConfigError, match="does not match its id"):
        config.load(environ)


def test_addresses(environ):
    given = {**environ, "CONNECT_PUBLIC_URL": "https://bkn.example.com:8443/"}
    assert config.load(given).public_url == "https://bkn.example.com:8443"
    for bad in ("bkn.example.com", "ftp://x", "https://x/?a=1", "https://"):
        with pytest.raises(config.ConfigError, match="CONNECT_PUBLIC_URL"):
            config.load({**environ, "CONNECT_PUBLIC_URL": bad})


@pytest.mark.parametrize(
    "name, value", [("CONNECT_PORT", "0"), ("RDSPORT", "x"), ("CONNECT_LOG_LEVEL", "loud")]
)
def test_other_bad_values_are_refused(environ, name, value):
    with pytest.raises(config.ConfigError, match=name):
        config.load({**environ, name: value})


def test_where_the_platform_is(environ):
    assert config.load(environ).notify_url == "http://bkn-notify:8080"
    settings = config.load({**environ, "BKN_NOTIFY_URL": ""})
    assert settings.notify_url is None
    assert (settings.hydra_admin_url, settings.safe_url) == (
        "http://bkn-safe-hydra-admin:4445",
        "http://bkn-safe:3000",
    )
    settings = config.load(
        {**environ, "CONNECT_HYDRA_ADMIN_URL": "http://h:1/", "CONNECT_SAFE_URL": "http://s"}
    )
    assert (settings.hydra_admin_url, settings.safe_url) == ("http://h:1", "http://s")
    with pytest.raises(config.ConfigError, match="CONNECT_SAFE_URL"):
        config.load({**environ, "CONNECT_SAFE_URL": "bkn-safe:3000"})


def test_the_audit_is_off_or_complete(environ):
    assert config.load({**environ, "BKN_AUDIT_ENVIRONMENT": "production"}).audit is None
    complete = {
        "BKN_AUDIT_KAFKA_BROKERS": "kafka:9092",
        "BKN_AUDIT_ENVIRONMENT": "production",
        "BKN_AUDIT_KAFKA_USERNAME": "u",
        "BKN_AUDIT_KAFKA_PASSWORD": "kafka-password",
    }
    settings = config.load({**environ, **complete})
    assert settings.audit == config.Audit("kafka:9092", "u", "kafka-password", "production")
    assert "kafka-password" not in repr(settings)
    for name, value in (*((name, "") for name in list(complete)[1:]), ("BKN_AUDIT_ENVIRONMENT", "live")):
        with pytest.raises(config.ConfigError, match=name):
            config.load({**environ, **complete, name: value})


def test_what_no_connection_may_lead_to(environ):
    assert config.load(environ).internal_hosts == Internal()
    given = config.load({**environ, "CONNECT_INTERNAL_HOSTS": "*.svc, mariadb ,10.96.0.0/12"})
    assert given.internal_hosts == Internal.parse("*.svc,mariadb,10.96.0.0/12")
    for bad in ("10.96.0.0/33", "*svc", "http://mariadb"):
        with pytest.raises(config.ConfigError, match="CONNECT_INTERNAL_HOSTS"):
            config.load({**environ, "CONNECT_INTERNAL_HOSTS": bad})


def test_the_client_document_needs_an_https_address(environ):
    assert config.load(environ).client_metadata_document is False
    asked = {**environ, "CONNECT_CLIENT_METADATA_DOCUMENT": "true"}
    assert config.load({**asked, "CONNECT_PUBLIC_URL": "https://bkn.example.com"}).client_metadata_document
    for bad in ("", "http://bkn.example.com"):
        with pytest.raises(config.ConfigError, match="needs an https CONNECT_PUBLIC_URL"):
            config.load({**asked, "CONNECT_PUBLIC_URL": bad})
    with pytest.raises(config.ConfigError, match="is not true or false"):
        config.load({**asked, "CONNECT_CLIENT_METADATA_DOCUMENT": "yes"})
