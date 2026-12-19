-- audit_log email reverz (000025; GitLab). Jediná schémová
-- zmena tejto migrácie je pridaný stĺpec, preto down = DROP COLUMN (rovnaká
-- úvaha ako 000021:15-16).
ALTER TABLE audit_log DROP COLUMN IF EXISTS email;
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
