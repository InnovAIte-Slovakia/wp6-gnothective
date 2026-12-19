-- mute_rule — revert (000024). Rollback = drop tabuľky (nová DDL je jediná
-- schémová zmena žiadne ALTERy — rovnaká úvaha ako 000022/000023).
DROP TABLE IF EXISTS mute_rule;
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
