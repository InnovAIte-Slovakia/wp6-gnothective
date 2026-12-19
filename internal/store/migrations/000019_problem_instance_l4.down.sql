-- E-02 problem_instance — revert kotvy staleness + L4 score (000019).
-- Oba stĺpce sú additive (000002 ich nepoužíva), DROP ich vracia na stav .
ALTER TABLE problem_instance
    DROP COLUMN IF EXISTS last_change,
    DROP COLUMN IF EXISTS priority_score;
-- Generated/modified by AI Kilo, used model litellm/glm-5.3
