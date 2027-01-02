-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

-- bkn-connect: connections to external systems and the credentials for them.
--
-- A connection belongs to one resource, an MCP server for now. Its settings are
-- kept per environment (MCP uses 'prod' only). A grant is what one holder, all
-- users together or one user, authorized with OAuth. References say which
-- resource uses the connection; without any it is deleted. Notices are the
-- notifications sent to bkn-notify and not closed yet.
--
-- f_secret is AES-GCM ciphertext bound to its row; f_key_id names the key.
-- Times are UTC.

USE openbkn;

-- One connection. f_type: mcp. f_name: the resource's name, shown when a user
-- authorizes. f_auth_type: static, oauth_shared or oauth_personal.
-- f_idempotency_key: a repeated create returns the same connection.
CREATE TABLE IF NOT EXISTS t_connection (
    f_connection_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_type VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_name VARCHAR(255) NOT NULL,
    f_auth_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_idempotency_key VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_created_by VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_created_at DATETIME(6) NOT NULL,
    f_updated_by VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (f_connection_id),
    UNIQUE KEY uq_connection_idempotency (f_idempotency_key)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- The settings of a connection in one environment.
--   f_verify_tls    whether to check the authorization server's certificate
--   f_oauth         JSON: issuer, endpoints, client id and how it was
--                   registered, scopes, resource, redirect address
--   f_static_items  JSON: where each fixed credential goes and its name, never
--                   its value
--   f_secret        the fixed credentials, or the client secret
--   f_generation    of the fixed credentials or the client settings
--   f_rejected_at   since when the other side rejects them, NULL when it does not
--   f_tested_at     last test of the current settings, cleared when they change;
--                   f_test_error is its reason code, NULL when it passed
CREATE TABLE IF NOT EXISTS t_connection_env (
    f_connection_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_env VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'prod',
    f_address VARCHAR(2048) NOT NULL,
    f_verify_tls TINYINT(1) NOT NULL DEFAULT 1,
    f_oauth TEXT NULL,
    f_static_items TEXT NULL,
    f_secret MEDIUMTEXT NULL,
    f_key_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
    f_generation BIGINT UNSIGNED NOT NULL DEFAULT 0,
    f_rejected_at DATETIME(6) NULL,
    f_tested_at DATETIME(6) NULL,
    f_test_error VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
    f_updated_by VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (f_connection_id, f_env)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- What one holder authorized. f_holder: shared, or user:<user id>.
--   f_status        active or invalid; f_reason: expired, refused or
--                   client_changed
--   f_secret        the access token and the refresh token
--   f_needed_scopes to ask for at the next authorization
--   f_account       the external account's name, for display only
--   f_expires_at    NULL when the other side gave no lifetime
--   f_lock_until    one request refreshes the tokens at a time
CREATE TABLE IF NOT EXISTS t_connection_grant (
    f_grant_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_connection_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_env VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'prod',
    f_holder VARCHAR(140) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_reason VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
    f_generation BIGINT UNSIGNED NOT NULL,
    f_secret MEDIUMTEXT NULL,
    f_key_id VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NULL,
    f_scopes TEXT NULL,
    f_needed_scopes TEXT NULL,
    f_account VARCHAR(255) NULL,
    f_expires_at DATETIME(6) NULL,
    f_lock_until DATETIME(6) NULL,
    f_authorized_by VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_authorized_at DATETIME(6) NOT NULL,
    f_last_used_at DATETIME(6) NULL,
    PRIMARY KEY (f_grant_id),
    UNIQUE KEY uq_connection_grant (f_connection_id, f_env, f_holder),
    INDEX idx_connection_grant_holder (f_holder)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Which resource of which service uses a connection. f_service:
-- agent-operator-integration. f_resource_type: mcp. f_slot: draft or release.
CREATE TABLE IF NOT EXISTS t_connection_ref (
    f_connection_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_env VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'prod',
    f_service VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_resource_type VARCHAR(32) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_resource_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_slot VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_created_at DATETIME(6) NOT NULL,
    PRIMARY KEY (f_connection_id, f_env, f_service, f_resource_type, f_resource_id, f_slot),
    INDEX idx_connection_ref_resource (f_service, f_resource_type, f_resource_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Notifications not closed yet. f_dedup_key is the one sent to bkn-notify.
-- f_holder: user:<user id>, or shared for one to the administrators.
-- f_published_at: NULL until bkn-notify has accepted it.
CREATE TABLE IF NOT EXISTS t_connection_notice (
    f_dedup_key VARCHAR(191) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_connection_id VARCHAR(40) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_env VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT 'prod',
    f_holder VARCHAR(140) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    f_created_at DATETIME(6) NOT NULL,
    f_published_at DATETIME(6) NULL,
    PRIMARY KEY (f_dedup_key),
    INDEX idx_connection_notice_holder (f_connection_id, f_env, f_holder)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
