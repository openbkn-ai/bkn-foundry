-- Copyright openbkn.ai
-- Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

USE openbkn;

-- A task Agent's run keeps how far it has got on its task row for the page to
-- follow (the what-if stages do). The what-if Agents themselves are seeded by
-- the enterprise edition.
alter table t_agent_task
    add column if not exists f_progress json null after f_output;
