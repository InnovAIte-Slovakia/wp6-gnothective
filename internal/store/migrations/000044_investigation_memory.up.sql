-- investigation_memory — modelom riadená pamäť investigácie (
-- časť B). NIE JE correction_memory (000029): correction_memory je korekcia
-- z ľudského feedbacku pre NOVÉ vyšetrovania, investigation_memory je fakt,
-- ktorý si model zapísal POČAS behu a ktorý prežíva kompresiu transkriptu.
--
-- PREČO: lead turn nesie celý transkript v jednom requeste a compactOldResults
-- komprimuje staré tool-resulty — bez perzistentnej pamäte model stratí fakty
-- z ~3. kroku do ~20. kroku. Riadok je append-only (žiadna edit/delete cesta):
-- turn = poradie kroku behu, fact = ≤500 znakov (validácia v agentloop, nie
-- DDL), evidence_ids ≥ 1 = P3 kontrakt „fakt bez dôkazu nie je fakt" (CHECK je
-- poistka; primárna validácia je v agentloop vrstve). FK CASCADE = rovnaká
-- konvencia ako 000029 correction_memory — pamäť zaniká s investigáciou.
--
-- Zámerne BEZ DEFAULT na evidence_ids: DEFAULT '{}' + CHECK (cardinality >= 1)
-- by vytvoril cestu, ktorá pri vynechaní stĺpca padne až na constraint;
-- NOT NULL bez defaultu vynucuje tvar už na úrovni INSERTu.
CREATE TABLE investigation_memory (
    id               uuid        PRIMARY KEY,
    investigation_id uuid        NOT NULL,
    turn             integer     NOT NULL,
    fact             text        NOT NULL,
    evidence_ids     uuid[]      NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT investigation_memory_investigation_fkey
        FOREIGN KEY (investigation_id) REFERENCES investigation (id) ON DELETE CASCADE,
    CONSTRAINT investigation_memory_evidence_ids_nonempty
        CHECK (cardinality(evidence_ids) >= 1)
);

CREATE INDEX investigation_memory_investigation_idx ON investigation_memory (investigation_id);

-- evidence.complete / evidence.full_loaded_at — P3 stavy dôkazu .
--
-- complete = uložená forma je plný payload (true) alebo orezaný bounded render
-- po retenčnom downsizingu (false). DEFAULT true je vecný, nie pohodlný:
-- od #253 (časť A) ingest ukladá PLNÝ payload, takže historické riadky
-- complete=true zodpovedá realite. Additive + DEFAULT = zero-diff pre existujúce
-- čítania (rovnaká úvaha ako 000038 eliminated_by / 000042 entries).
--
-- full_loaded_at = kedy model naposledy dostal PLNÚ uloženú formu (doRefetch
-- render alebo supplementation). NULL = nikdy. Zostáva nastavený aj po
-- downsizingu: je to AUDIT fakt („model videl plné dáta"), nie stav úložiska —
-- downsizing mení uložený tvar, nemení históriu behu.
ALTER TABLE evidence ADD COLUMN complete boolean NOT NULL DEFAULT true;
ALTER TABLE evidence ADD COLUMN full_loaded_at timestamptz;

-- Generated/modified by AI Kilo, used model ornith-1.5
