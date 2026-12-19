-- notification_tier_state — revert (000022). Rollback = drop tabuľky (ADR
-- D2 dôsledky: nová DDL je jediná schémová zmena žiadne ALTERy).
DROP TABLE IF EXISTS notification_tier_state;
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
