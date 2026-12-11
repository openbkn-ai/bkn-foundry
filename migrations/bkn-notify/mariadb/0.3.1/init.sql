-- Copyright (c) 2026 OpenBKN
-- SPDX-License-Identifier: LicenseRef-OpenBKN
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

-- bkn-notify: in-app notifications, one row per recipient, and one dedup key
-- record per (source, dedup_key) that serialises publishing and closing.

USE openbkn;

CREATE TABLE IF NOT EXISTS bkn_notify_notification (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    recipient_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    source VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    kind VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    dedup_key VARCHAR(191) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    params TEXT NOT NULL,
    fallback_title VARCHAR(200) NOT NULL,
    link VARCHAR(1024) NULL,
    actions TEXT NULL,
    todo_reminder TINYINT(1) NOT NULL DEFAULT 0,
    created_at DATETIME(6) NOT NULL,
    read_at DATETIME(6) NULL,
    seen_at DATETIME(6) NULL,
    closed_at DATETIME(6) NULL,
    deleted_at DATETIME(6) NULL,
    expire_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_bkn_notify_dedup (recipient_id, source, dedup_key),
    INDEX idx_bkn_notify_inbox (recipient_id, deleted_at, id),
    INDEX idx_bkn_notify_unread (recipient_id, read_at, deleted_at, id),
    INDEX idx_bkn_notify_unseen (recipient_id, seen_at, deleted_at, todo_reminder),
    INDEX idx_bkn_notify_source_key (source, dedup_key),
    INDEX idx_bkn_notify_expire (expire_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS bkn_notify_key (
    source VARCHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    dedup_key VARCHAR(191) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    closed_at DATETIME(6) NULL,
    expire_at DATETIME(6) NOT NULL,
    PRIMARY KEY (source, dedup_key),
    INDEX idx_bkn_notify_key_expire (expire_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
