-- service_config reverz (000026; GitLab). Jediná schémová
-- zmena tejto migrácie je nová tabuľa, preto down = DROP TABLE (rovnaká
-- úvaha ako 000021/000025: single-object migrácia, žiadny redesign).
DROP TABLE IF EXISTS service_config;
-- Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
