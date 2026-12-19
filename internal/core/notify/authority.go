package notify

import (
	"fmt"
	"sort"
	"strings"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// Authority matrix (E5, F-501:191; §2.6 riadok 350) — komu ide
// notifikácia určuje VLASTNÍCTVO problému, nie flow:
//   - AI problém (služba v AIServices) → AI recipienti (v1 literal
//     „operator-a" CSV — viac adries = jeden e-mail s viacerými
//     RCPT, nie viac e-mailov),
//   - aplikčný problém → vlastník služby (service → owner mapa),
//   - infra problém → infra recipienti (CSV, rovnaká sémantika),
//   - multi-service kopa → UNION vlastníkov VŠETKÝCH dotknutých služieb
//     (dedup + sort), príznak multi_service = >1 príjemca Z RÔZNYCH služieb
//     (viac CSV príjemcov z jednej služby multi-service NIE je).
//
// Prázdny union (napr. neznáma služba bez mapovania a bez fallbacku) →
// rule.Target, aby matchnuté pravidlo nikdy nevyprodukovalo nula príjemcov
// (AK-501-2). Mapovanie je konfiguračné (GNOT_NOTIFY_SERVICE_OWNERS CSV),
// nie hardcoded v kóde — vlastnícke vzťahy mení admin, nie release.

// AuthorityConfig — konfigurácia authority matrix. Všetky polia majú
// bezpečné zero-value správanie: prázdny AI recipient aj služobná mapa =
// príjemcovia padajú na rule.Target.
type AuthorityConfig struct {
	// AIRecipients — komu patria AI problémy (v1 „operator-a").
	// CSV z GNOT_NOTIFY_AI_RECIPIENT: viac adries = jeden e-mail s viacerými
	// RCPT (union), nie viac e-mailov. Loader zahodí prázdne položky ako
	// chybu montáže; prázdne ADRESY sa defenzívne filtrujú v Resolve.
	AIRecipients []string
	// InfraRecipients — komu patria infra problémy (infra tím). Prázdne =
	// infra služby bez mapovania padajú na Target. CSV, rovnaká sémantika
	// ako AIRecipients.
	InfraRecipients []string
	// ServiceOwners — služba → vlastník (e-mail). Zdroj:
	// GNOT_NOTIFY_SERVICE_OWNERS CSV (`svc=addr,...`).
	ServiceOwners map[string]string
	// AIServices — mená služieb/komponentov považovaných za AI cestu (opt.).
	AIServices []string
	// InfraCategories — kategórie (triage.Category) považované za infra
	// problém (opt.; napr. k8s/net). Prázdne = klasifikácia len podľa
	// služieb (AI vs mapovaný vlastník).
	InfraCategories []string
}

// Recipients — výsledok authority routing: dedup + zoradení príjemcovia
// a príznak multi-service kopy (rôzni vlastníci → predmet „multi-service",
// §2.6).
type Recipients struct {
	// Addresses — dedup + sort (deterministické poradie, AK-501-2).
	Addresses []string
	// MultiService — true keď union obsahuje >1 príjemcu z rôznych služieb.
	MultiService bool
}

// ResolveRecipients — authority matrix nad službami/kategóriami kopy.
// Deterministické: výsledok závisí len od vstupu (mapy sa triedia).
//
// Poradie priority pre jednu službu:
//  1. AI služba (v AIServices) → AIRecipients (všetky CSV adresy),
//  2. mapovaný vlastník (ServiceOwners) → vlastník,
//  3. nemapovaná služba v infra kategórii → InfraRecipients (všetky),
//  4. inak → preskočená (union môže ostať prázdny).
//
// MultiService = >1 príjemca Z RÔZNYCH služieb: viac CSV príjemcov z JEDNEJ
// služby (napr. 3 AI recipienti) nie je multi-service kopa — predmet
// „multi-service" rezervujeme pre kopy zasahujúce viac vlastníckych tímov
// (§2.6 E5). Príjemcovia z jednej služby = jeden e-mail, viac RCPT.
func ResolveRecipients(ctx domain.NotificationContext, cfg AuthorityConfig) Recipients {
	owners := make(map[string]struct{})
	contributing := 0 // služby, ktoré do unionu pridali aspoň jednu adresu
	for _, svc := range ctx.Services {
		if svc = strings.TrimSpace(svc); svc == "" {
			continue
		}
		added := false
		for _, addr := range cfg.ownersFor(svc, ctx) {
			if addr = strings.TrimSpace(addr); addr != "" {
				owners[addr] = struct{}{}
				added = true
			}
		}
		if added {
			contributing++
		}
	}
	multi := len(owners) > 1 && contributing > 1
	addr := make([]string, 0, len(owners))
	for a := range owners {
		addr = append(addr, a)
	}
	sort.Strings(addr)
	return Recipients{Addresses: addr, MultiService: multi}
}

// ownersFor — príjemcovia jednej služby podľa priority (AI > mapa > infra).
// Vracia 0..n adries — AI/infra bucket môže mať viac CSV príjemcov; prázdne
// položky nefiltruje tu, ale ResolveRecipients (jediné miesto filtra).
func (c AuthorityConfig) ownersFor(svc string, ctx domain.NotificationContext) []string {
	if containsFold(c.AIServices, svc) {
		return c.AIRecipients
	}
	if owner, ok := c.ServiceOwners[svc]; ok && strings.TrimSpace(owner) != "" {
		return []string{strings.TrimSpace(owner)}
	}
	if containsFold(c.InfraCategories, categoryFor(svc, ctx)) {
		return c.InfraRecipients
	}
	return nil
}

// categoryFor — kategória kopy; služba nesie kategóriu kopy (member
// categories), keďže v1 nemá per-service kategóriu. Ak kopa nemá kategórie,
// vráti sa prvá/„".
func categoryFor(_ string, ctx domain.NotificationContext) string {
	if len(ctx.MemberCategories) == 0 {
		return ""
	}
	return ctx.MemberCategories[0]
}

// FinalRecipients — union príjemcov s fallbackom na rule.Target (AK-501-2):
// matchnuté pravidlo nikdy nekončí s nula príjemcami. Ak union aj target sú
// prázdne, vráti prázdny zoznam — volajúci to loguje ako konfiguračnú chybu
// (nie tichý skip).
func FinalRecipients(ctx domain.NotificationContext, cfg AuthorityConfig, ruleTarget string) Recipients {
	r := ResolveRecipients(ctx, cfg)
	if len(r.Addresses) == 0 {
		if t := strings.TrimSpace(ruleTarget); t != "" {
			return Recipients{Addresses: []string{t}, MultiService: false}
		}
	}
	return r
}

// containsFold — case-insensitive membership (mená služieb z Orbit nie sú
// garantovane case-normalizované).
func containsFold(list []string, v string) bool {
	for _, s := range list {
		if strings.EqualFold(strings.TrimSpace(s), strings.TrimSpace(v)) {
			return true
		}
	}
	return false
}

// ParseServiceOwners — CSV `svc=addr,...` → mapa. Prázdna hodnota je platná
// (= žiadne mapovanie), prázdna položka alebo chýbajúce `=` je chyba
// (tichá medzera vo vlastníctve by znamenala nula príjemcov).
func ParseServiceOwners(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	out := make(map[string]string)
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			return nil, fmt.Errorf("notify: GNOT_NOTIFY_SERVICE_OWNERS: prázdna položka v %q", raw)
		}
		svc, addr, ok := strings.Cut(part, "=")
		svc = strings.TrimSpace(svc)
		addr = strings.TrimSpace(addr)
		if !ok || svc == "" || addr == "" {
			return nil, fmt.Errorf("notify: GNOT_NOTIFY_SERVICE_OWNERS: položka %q nie je tvaru svc=addr", part)
		}
		if _, dup := out[svc]; dup {
			return nil, fmt.Errorf("notify: GNOT_NOTIFY_SERVICE_OWNERS: duplicitná služba %q", svc)
		}
		out[svc] = addr
	}
	return out, nil
}

// Generated/modified by Hermes Agent (2026-12-02), used model gti-litellm/glm-5.3: AI/Infra recipienti ako CSV zoznamy (GNOT_NOTIFY_*_RECIPIENT); MultiService = >1 príjemca z rôznych služieb
// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
