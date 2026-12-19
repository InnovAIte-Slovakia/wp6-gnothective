-- Reverz 000041 (D2): späť na pending|delivered|failed.
--
-- Riadky v dead_letter by po návrate CHECK množiny porušili constraint, preto
-- sa najprv premapujú na `failed` (konzervatívne: riadok ostáva mimo fronty a
-- nesie last_error — historia sa nestráca, len sa zúži slovník stavov).
-- Poradie je viazané: UPDATE → DROP nového CHECK → ADD starého CHECK → DROP
-- stĺpca (stĺpec nesie dáta len pre stav, ktorý práve zanikol).
UPDATE notification_outbox SET state = 'failed' WHERE state = 'dead_letter';

ALTER TABLE notification_outbox DROP CONSTRAINT notification_outbox_state_check;
ALTER TABLE notification_outbox ADD CONSTRAINT notification_outbox_state_check
    CHECK (state IN ('pending', 'delivered', 'failed'));

ALTER TABLE notification_outbox DROP COLUMN dead_lettered_at;

-- Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
