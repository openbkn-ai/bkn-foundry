-- Copyright openbkn.ai
--
-- Licensed under the OpenBKN License.
-- See LICENSE-OPENBKN.txt in the repository root.

USE openbkn;

CREATE TABLE IF NOT EXISTS t_model_request_receipt (
    f_request_id VARCHAR(50) NOT NULL,
    f_client_request_id CHAR(36) NOT NULL,
    f_agent_task_id CHAR(36) NOT NULL,
    f_account_id VARCHAR(128) NOT NULL,
    f_account_type VARCHAR(10) NOT NULL,
    f_receipt JSON NOT NULL,
    PRIMARY KEY (f_request_id),
    KEY idx_model_request_task (f_account_id, f_account_type, f_agent_task_id, f_client_request_id)
) ENGINE=InnoDB DEFAULT CHARSET=utf8mb4;
