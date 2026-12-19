// Healthz F-803 surface (requirement S3, §2.10; F-803) —
// dependency-aware agregát + outbox polia na GET /healthz.
//
// Vrstvenie (§4.5): api NESMIE importovať core/deps, store ani
// telemetry — konzument (api) tu deklaruje ÚZKY čítací seam a implementáciu
// nasadí kompozičný koreň cmd/gnothective adaptérom nad deps.Registry a outbox
// repo (rovnaký režim ako Read seams v readapi.go a FlowInventory).
//
// SEMANTIKA LIVENESS (nemenná, F-803): /healthz je KUBE LIVENESS sonda —
// NIKDY nepadá na externých závislostiach (to je /readyz, ktorý padá len pri
// DB down: deps.Registry.Ready). Rozšírenie preto PRIDÁVA polia do tela a
// drží 200; stav závislostí sa reportuje, nezastavuje službu (§2.10
// „výpadok degraduje kvalitu, nikdy nezastaví službu“).
//
// D6 (impl-plan): polia tohto payloa SÚ zdroj dát pre GUI badge — žiadne GUI
// v M4a, badge číta odtiaľto.
//
// NIL SEAM = starý tvar: bez nasadeného seam-u (minimálna binárka / testy bez
// závislostí) odpoveď nesie len status+service — presne to, čo číta CI brána
// (ci/openapi-validate bootuje binárku a sonduje /healthz).
package api

// HealthDep — jeden riadok agregátu závislostí (`db:ok`) v telá /healthz
// (F-803 formát „db:ok, loki:degraded, smtp:down"). `State` je kanonická
// hodnota (ok|degraded|down|unknown) — bounded množina.
type HealthDep struct {
	// Name — meno závislosti (label `dep`; db|loki|llm|keycloak|smtp +
	// report_persistence — review finding S-M2: interný signál perzistencie
	// reportov, nie externá sonda; stav down = ≥1 zlyhanie za okno 15 min).
	// Generated/modified by AI Kilo, used model litellm/ornith-1.5
	Name string
	// State — stav závislosti (ok|degraded|down|unknown).
	State string
}

// HealthStatus — agregát pre /healthz (F-803 + D5/D6). Nenesie časy ani
// chybové texty: sonda odpovedá ROZHODNUTÍM, nie forenznou stopou (rovnaká
// úvaha ako deps.Status: chyba patrí do logu, nie do health odpovede).
type HealthStatus struct {
	// Deps — stav sledovaných závislostí (poradie montáže: db, loki, llm,
	// keycloak, smtp, report_persistence — posledný riadok je interný signál,
	// nie pingovaná závislosť; §2.10 matica sa tým nemení).
	Deps []HealthDep
	// OutboxDepth — počet pending riadkov fronty doručenia (D5; rovnaká
	// hodnota ako gauge gnothective_outbox_depth).
	OutboxDepth int
	// OldestPendingSeconds — vek najstaršieho pending riadku v sekundách
	// (D5); 0 pri prázdnej fronte (merateľný stav, nie chýbajúca hodnota).
	OldestPendingSeconds float64
	// PendingCount — počet nespracovaných správ = badge-relevantný počet
	// (D6). V M4a je totožný s OutboxDepth (pending = čaká na doručenie);
	// pole je samostatné, lebo badge je kontrakt a hĺbka je metrika — majú
	// sa vyvíjať nezávisle.
	PendingCount int
	// Reason — dôvod trvajúceho výpadku v ľudskej podobe (D4, issue
	// review finding AK-2): „smtp unreachable >5m (od 2026-10-27T20:00:00Z)".
	// Prázdne = žiadny eskalovaný výpadok (pod prahom / zotavené). Text
	// skladá kompozičný koreň z deps.Status.DegradationReason; api vrstva
	// ho len nesie — nepozná prahy ani závislosti (vrstvenie §4.5).
	Reason string
	// DeadLetterCount — počet notifikačných správ, ktoré po N pokusoch skončili
	// v dead-letteri (D6, review finding AK-1/AK-2). >0 = notifikácie, ktoré
	// sa už bez zásahu operátora nikdy nedoručia → admin karta + globálny banner.
	// Čítanie je best-effort (chyba ⇒ 0): liveness sa nemení, rovnaká disciplína
	// ako OutboxDepth (chyba čítania nesmie vyrobiť 5xx).
	DeadLetterCount int
	// NotificationsUndelivered — prezentačný odvodený príznak globálneho banneru
	// „notifikácie nedoručované" (D5, AK-2). Počíta ho guiHealthChipFrom (jediný
	// GUI choke point), NIE šablóna: signál = eskalovaný dôvod (Reason) alebo
	// dead-letter riadky (DeadLetterCount). healthResponseFrom ho zámerne
	// neprenáša — /healthz telo nesie fakty, nie prezentačné príznaky.
	NotificationsUndelivered bool
	// OutboxBadgeAdminLink — prezentačný odvodený príznak odkazu outbox badge
	// (F-803): true ⇒ badge je odkaz na /admin (role admin+ tam má
	// prístup); false ⇒ badge je neodkazový indikátor (nižšia rola by na /admin
	// dostala 403 → mŕtvy klik). Počíta ho guiHealthChipFrom z úrovne session
	// (jediný GUI choke point), NIE šablóna; healthResponseFrom ho zámerne
	// neprenáša — rovnaká disciplína ako NotificationsUndelivered.
	OutboxBadgeAdminLink bool
}

// HealthStatusProvider — čítací seam F-803 pre /healthz. Implementáciu nasadí
// cmd (deps.Registry.Snapshot + outbox repo). Nil = starý tvar odpovede.
type HealthStatusProvider interface {
	// HealthStatus — aktuálny agregát. Chyba čítania outboxu sa NEpropaguje
	// ako HTTP chyba (liveness nekontroluje závislosti): provider ju rieši
	// sám (napr. hĺbka ostáva na poslednej známej) — tento seam ju nevidí.
	HealthStatus() HealthStatus
}

// WithHealthStatus — nasadi F-803 agregát na GET /healthz (requirement S3).
// Bez nasadenia ostáva odpoveď v starom tvare (status+service) — sonda
// nekontroluje závislosti, ktoré v binárke ani nie sú.
func WithHealthStatus(p HealthStatusProvider) ServerOption {
	return func(s *Server) { s.health = p }
}

// Modified by AI Kilo, used model litellm/ornith-1.5 (requirement S3 #40: outbox drain worker + smtp deps unit + healthz F-803 agregát + gnothective_outbox_depth producer + GNOT_NOTIFY_OUTBOX_* config)
// Modified by AI Kilo, used model litellm/ornith-1.5 (review finding S-M2: HealthDep dep-set komentár doplnený o report_persistence — signál perzistencie reportov v tele /healthz, liveness 200 nezmenená)

// Modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash (review finding S5 D5/D6/AK-2: HealthStatus.DeadLetterCount (best-effort čítanie, chyba ⇒ 0) + NotificationsUndelivered (prezentačný príznak banneru, počíta guiHealthChipFrom, /healthz ho nesie len ako fakty)

// Modified by AI Kilo (csa-implementor), used model gti-litellm/deepseek-v4.1-flash (guiHealthChipFrom dostáva úroveň session a odvodzuje HealthStatus.OutboxBadgeAdminLink (admin+ ⇒ badge odkaz na /admin, nižšie roly ⇒ neodkazový indikátor); action-failure re-rendery volajú s RoleLevel(data.Level))
