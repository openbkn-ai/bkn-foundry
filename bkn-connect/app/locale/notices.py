# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""What a notice says where Studio has no text of its own for it: in mails, and for an older Studio.

By ``Problem.kind``; the names with ``bkn-connect.`` in front are in docs/api/bkn-notify/kinds.md.
"""

TITLES = {
    "grant.missing": "“{}”需要你的授权",
    "grant.expired": "你对“{}”的授权已失效，请重新授权",
    "grant.insufficient": "你对“{}”的授权范围不足，请重新授权",
    "shared_grant.expired": "“{}”的共享授权已失效或范围不足，请重新授权",
    "credential.rejected": "“{}”的凭据被拒绝，请检查或更换",
    "client.rejected": "“{}”的登录设置被授权服务器拒绝，请检查",
}
