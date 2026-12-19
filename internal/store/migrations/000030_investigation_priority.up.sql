-- investigation.priority — priorita vyšetrovania (R1b/D3, fáza 1,
-- design catalogue §13.8). Funnel ju už predáva (bandPriority → Trigger(WithPriority)), ale
-- stĺpec neexistoval → každý DB readback (ListByStates) vrátil zero-value →
-- NormalizePriority → PrioP4 a claim poradie ostalo FIFO (staré P4 pred novými P1).
-- DEFAULT 4 = PrioP4 (D3: resumed/neznáma → P4); CHECK 1..4 = bandy P1..P4
-- (semaphore.go). Additive: existujúce riadky dostanú 4. Bez nového indexu
-- (vedome odložené, mimo AK #171 — claim dotaz beží nad investigation_state_idx).
ALTER TABLE investigation ADD COLUMN priority SMALLINT NOT NULL DEFAULT 4 CHECK (priority BETWEEN 1 AND 4);
-- Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
