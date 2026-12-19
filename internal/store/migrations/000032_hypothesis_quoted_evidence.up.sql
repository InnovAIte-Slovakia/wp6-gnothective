-- hypothesis.quoted_evidence — S-7 : forenzná
-- perzistencia „prečo claim zlyhal". Po ApplyDowngrade sa claim presunie do
-- hypotheses[] ako UNRESOLVED; evidence_ids sa už perzistovali, ale
-- quoted_evidence (snippety, ktoré gate odmietol) sa stratili — v E-06
-- ostal len text/status/elimination_reason. Additívny jsonb stĺpec
-- (konvencia 000031: jsonb dokument + DEFAULT '[]'), takže existujúce riadky
-- sa čítajú ako doteraz (zero-diff); žiadna nová tabuľa.
ALTER TABLE hypothesis
    ADD COLUMN quoted_evidence JSONB NOT NULL DEFAULT '[]'::jsonb;
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
