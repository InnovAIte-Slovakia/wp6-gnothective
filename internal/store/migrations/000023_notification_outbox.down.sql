-- notification_outbox — revert (000023). Rollback = drop tabuľky (nová DDL je
-- jediná schémová zmena žiadne ALTERy — rovnaká úvaha ako 000022).
DROP TABLE IF EXISTS notification_outbox;
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
