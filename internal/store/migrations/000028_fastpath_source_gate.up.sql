-- S-07 fast-path aktivácia VÝHRADNE source=human_confirmed (design catalogue:39 E-09,
-- / S2): llm_candidate NEMÔŽE aktivovať fast-path bez
-- editor/admin potvrdenia (žiadna self-confirmation slučka). Druhá obranná
-- vrstva ku kód gate v Activate (repo_memory.go) — zastaví aj priame SQL,
-- ktoré obíde repository.
--
-- Knižnica je v1 prázdna (žiadny aktivovaný llm_candidate riadok), preto
-- ADD CONSTRAINT overí existujúce riadky okamžite; NOT VALID + VALIDATE by
-- bolo potrebné až pri budúcich dátach, ktoré by pravidlo porušovali.
ALTER TABLE known_pattern
    ADD CONSTRAINT known_pattern_activation_source_gate
    CHECK (NOT activated OR source = 'human_confirmed');
-- Generated/modified by AI Kilo, used model litellm/ornith-1.5
