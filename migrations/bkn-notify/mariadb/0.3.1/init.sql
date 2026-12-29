-- Copyright (c) 2026 OpenBKN
-- SPDX-License-Identifier: LicenseRef-OpenBKN
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

-- bkn-notify: in-app notifications, one row per recipient and occurrence; one
-- dedup key record per (source, dedup_key) that serialises publishing and
-- closing; and one merge lock record per (recipient, merge_key) that
-- serialises the publishes that may merge into the same notification.
--
-- Repeated occurrences merge: a new row whose merge_key matches the
-- recipient's newest row, while that one is unread, not deleted, not closed
-- and not hidden, takes its repeat_count plus one, and the older row gets
-- superseded_by set to the new row's id. Rows with superseded_by set are
-- hidden from every view and count until they expire. merge_key is NULL for
-- todo reminders, which never merge.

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
    merge_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NULL,
    repeat_count INT UNSIGNED NOT NULL DEFAULT 1,
    superseded_by BIGINT UNSIGNED NULL,
    created_at DATETIME(6) NOT NULL,
    read_at DATETIME(6) NULL,
    seen_at DATETIME(6) NULL,
    closed_at DATETIME(6) NULL,
    deleted_at DATETIME(6) NULL,
    expire_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_bkn_notify_dedup (recipient_id, source, dedup_key),
    INDEX idx_bkn_notify_inbox (recipient_id, deleted_at, superseded_by, id),
    INDEX idx_bkn_notify_unread (recipient_id, read_at, deleted_at, superseded_by, id),
    INDEX idx_bkn_notify_unseen (recipient_id, seen_at, deleted_at, superseded_by, todo_reminder),
    INDEX idx_bkn_notify_merge (recipient_id, merge_key, id),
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

CREATE TABLE IF NOT EXISTS bkn_notify_merge_lock (
    recipient_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    merge_key CHAR(64) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    expire_at DATETIME(6) NOT NULL,
    PRIMARY KEY (recipient_id, merge_key),
    INDEX idx_bkn_notify_merge_lock_expire (expire_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

-- Outbound reminders: the channels each user turned on (no row means off), and
-- one row per notification and channel still to be sent or already handled,
-- written in the transaction that writes the notification.

CREATE TABLE IF NOT EXISTS bkn_notify_channel_setting (
    recipient_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    channel VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    mode VARCHAR(8) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    locale VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL DEFAULT '',
    updated_at DATETIME(6) NOT NULL,
    PRIMARY KEY (recipient_id, channel)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;

CREATE TABLE IF NOT EXISTS bkn_notify_outbound (
    id BIGINT UNSIGNED NOT NULL AUTO_INCREMENT,
    notification_id BIGINT UNSIGNED NOT NULL,
    recipient_id VARCHAR(128) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    channel VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    status VARCHAR(16) CHARACTER SET ascii COLLATE ascii_bin NOT NULL,
    digest TINYINT(1) NOT NULL DEFAULT 0,
    attempts INT UNSIGNED NOT NULL DEFAULT 0,
    next_attempt_at DATETIME(6) NOT NULL,
    created_at DATETIME(6) NOT NULL,
    sent_at DATETIME(6) NULL,
    expire_at DATETIME(6) NOT NULL,
    PRIMARY KEY (id),
    UNIQUE KEY uq_bkn_notify_outbound (notification_id, channel),
    INDEX idx_bkn_notify_outbound_due (status, next_attempt_at, id),
    INDEX idx_bkn_notify_outbound_sent (recipient_id, channel, status, sent_at),
    INDEX idx_bkn_notify_outbound_expire (expire_at)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4 COLLATE=utf8mb4_bin;
