-- arbitration: entries stĺpec .
--
-- PREČO: 000037 ukladala beh arbitráže iba ako AGGREGATE {m1a, m1b, m8,
-- false_proven_ids[], missed_proven_ids[]} — per-investigation arbitration
-- entries ostávali len v korpuse (`arbitration.json`). Dôsledok :
-- metriky M2/M6/M7 v pipeline nemajú z čoho počítať a padajú na
-- `awaiting_arbitration` (metrics.go StatusAwaitingArbitration), hoci beh
-- arbitráže prebehol — DB stopa je nečitateľná pre výpočet.
--
-- Tvar: entries = JSONB pole objektov {investigation_id, true_proven, answers}
-- (qualityreplay.ArbitrationEntry). Store obsah NEDECODUJE (konvencia
-- models.go, rovnaká ako counts/spot_check) — `internal/store` nesmie
-- importovať internal/qualityreplay, entries ostávajú nepriehľadné bajty.
--
-- DEFAULT '[]' je vecný, nie len pohodlný: historické behy entries nemajú
-- (000037 ich neukladala) a prázdne pole je čestné „beh bez entries", nie
-- chýbajúca hodnota — rovnaká úvaha ako spot_check (000037).
ALTER TABLE arbitration ADD COLUMN entries JSONB NOT NULL DEFAULT '[]';

-- Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
