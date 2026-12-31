# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

"""OAuth as the authorization part of the MCP specification 2026-07-28 describes it for clients.

``discovery`` finds the authorization server of an address, ``registration`` makes the platform known
to it, ``client`` holds what was agreed with it, ``flow`` sends a user there and back, ``grants``
keeps what came of it.
"""
