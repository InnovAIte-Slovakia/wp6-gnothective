-- report.data_limited + data_limited_sources — honest verdict anotácia
-- (Frozen Spec item 5, AK-2): UNRESOLVED kvôli chýbajúcim
-- dátovým zdrojom musí byť rozlíšiteľný od iného UNRESOLVED (design catalogue §14.6
-- GAP-5; target literal v investigate_adapters.go bol len v prompt texte).
-- data_limited = ≥1 pokus o unavailable tool počas behu (fact (b), per-run
-- akumulátor); data_limited_sources = pokusy ∪ heuristické citácie mien
-- nástrojov v report texte (provenance attempt|heuristic), zrkadlo
-- report.json polí (I2). Additívne: existujúce riadky dostanú
-- false / '[]' — staré reporty sa čítajú ako doteraz (zero-diff). jsonb
-- (nie text[]) — sources nesú štruktúrované objekty {name, provenance}
-- (konvencia jsonb pre štruktúrované dokumenty, 000029 precedent).
ALTER TABLE report
    ADD COLUMN data_limited BOOLEAN NOT NULL DEFAULT false,
    ADD COLUMN data_limited_sources JSONB NOT NULL DEFAULT '[]'::jsonb;
-- Generated/modified by AI Kilo, used model gti-litellm/glm-5.3
