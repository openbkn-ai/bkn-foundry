# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""The ways to authenticate. A new one is an entry here, not a branch elsewhere."""

from .base import AuthType, Call, Item, Material, Problem
from .oauth import OAuth
from .static import Static

__all__ = ["AUTH_TYPES", "AuthType", "Call", "Item", "Material", "Problem"]

AUTH_TYPES: dict[str, AuthType] = {
    "static": Static(),
    "oauth_shared": OAuth(shared=True),
    "oauth_personal": OAuth(shared=False),
}
