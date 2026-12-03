-- 004: where a proposal came from. '' is extraction or dedupe (every
-- proposal before this migration); 'mcp' is an agent's retract or supersede
-- of a phial in a shared pool. Apply treats the two differently.
ALTER TABLE proposals ADD COLUMN source TEXT NOT NULL DEFAULT '';
CREATE INDEX proposals_pending_by ON proposals(state, source, proposed_by);
