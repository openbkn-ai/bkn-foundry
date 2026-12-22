# Copyright openbkn.ai
#
# Licensed under the OpenBKN License.
# See LICENSE-OPENBKN.txt in the repository root.

"""Durable request-level receipts from the gateway's actual metering records."""

import json
from app.mydb.my_pymysql_pool import connect_execute_close_db, connect_execute_commit_close_db


@connect_execute_commit_close_db
def save_receipt(account_id, account_type, task_id, receipt, connection, cursor):
    cursor.execute(
        """INSERT INTO t_model_request_receipt
        (f_request_id,f_client_request_id,f_agent_task_id,f_account_id,f_account_type,f_receipt)
        VALUES (%s,%s,%s,%s,%s,%s)
        ON DUPLICATE KEY UPDATE f_request_id=f_request_id""",
        (receipt["gateway_request_id"], receipt["client_request_id"], task_id,
         account_id, account_type, json.dumps(receipt)),
    )


@connect_execute_close_db
def read_receipts(account_id, account_type, task_id, connection, cursor):
    cursor.execute(
        """SELECT f_receipt FROM t_model_request_receipt
        WHERE f_account_id=%s AND f_account_type=%s AND f_agent_task_id=%s""",
        (account_id, account_type, task_id),
    )
    return [json.loads(row["f_receipt"]) for row in cursor.fetchall()]
