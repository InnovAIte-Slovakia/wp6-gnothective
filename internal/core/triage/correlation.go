// L3 korelácia (typed adjacency) — F-205 (§F-205) + §2.2 L129.
//
// Dva problémy sa zluačia do jedného clusteru (root-cause kandidát) práve keď
// nastanú VŠETKY tri podmienky:
//
//  1. KATEGÓRIA KOMPATIBILNÁ — adjacency list kategórií; „kompatibilná“ =
//     priamo alebo cez JEDEN susedný hop (§2.2).
//  2. TYPOVANÝ ANCHOR PÁR — korelujú iba typové páry host↔host, ip↔ip,
//     ip↔host (cez Zabbix W2 inventár host↔IP), k8s-pod↔k8s-svc, proc↔proc
//     (CR-12, #165: rovnaký proces producenta — flow je exkluzívna identita,
//     cross-flow merge nemožný konštrukciou);
//     iné kombinácie anchorov nekorelujú. err:/svc: anchor nikdy nekoreluje
//     priamo — over-merge guard (čistý shared-anchor union-find zlúčil
//     53 rôznych problémov cez svc:litellm, overené na dátach, F-205).
//  3. ČASOVÉ OKNO — vzdialenosť aktivít problémov ≤ okno. Okno platí PER
//     PROBLÉMOVÝ PÁR (F-205 via okno k celému korelačnému rozhodnutiu,
//     nie per anchor pair), merané ako medzera medzi intervalmi aktivity
//     [FirstSeen, LastSeen] — prekrývajúce sa intervaly majú vzdialenosť 0.
//     Konzervatívne čítanie ambiguálneho F-205: koreluje iba priama časová
//     blízkosť aktivít; dlhé incidenty NEROZŠIRUJÚ okno — rieši ex-post
//     merge (UC-17), nie širšie okno.
//
// MERGE-ONLY: korelácia nikdy nerozdeľuje existujúce clustre; split =
// manuálny operátorský zásah (requirement, kontrakt S-18, FK cez E-03b).
package triage

import (
	"regexp"
	"strings"
	"time"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/anchorextract"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// DefaultCorrelationWindow — v1 default 30 min z replay analýzy 24-h
// reálnych dát (F-205: DNS 4→1 korelácia overená v okne).
const DefaultCorrelationWindow = 30 * time.Minute

// CorrelationWindow — aktívne okno L3 korelácie. SEAM pre v2 rekalibráciu
// (F-205: šírka 15/30/60 min × under-merge/over-merge rate na golden set
// replayoch): wiring nastaví z konfigurácie pred obsluhou udalostí.
// ShouldMerge použije always aktuálnu hodnotu; ShouldMergeWithin je čistá
// (globalku nemutujúca) varianta pre testy a budúce per-source okná.
var CorrelationWindow = DefaultCorrelationWindow

// HostIPInventory — seam pre Zabbix W2 inventár (INT-09): mapuje host FQDN
// na množinu jeho interface IP (podľa inventára). Default = nil = degradácia
// (F-205: pri výpadku W2 je ip↔host deaktivovaný, zvyšok adjacency
// aktívny; dôsledok = under-merge len, nikdy over-merge).
var HostIPInventory func(host string) []string

// categoryAdjacency — adjacency list kompatibilných kategórií (§2.2
// „Kategórie majú adjacency list ... kompatibilná kategória = priamo alebo
// cez jeden susedný hop“). Validované dáta (pôvodný plošný súbor dns/conn/
// http5xx/net) sú inkorporované ako priame hrany — správanie zachované.
// Hrana k8s↔net = §2.2 príklad „k8s↔network“; k8s↔dns/conn/http5xx
// potom platí cez jeden susedný hop (net). auth/certs/generic izolované
// (korelia len samy so sebou) — over-merge guard nad kategóriami, ktoré na
// dátach nefungovali. Pozn.: príklady „db↔app“ nemajú v kódu
// kategóriu (Category() = dns/conn/auth/certs/http5xx/k8s/net/generic) —
// neprekladáme ich, inventujeme len to, čo definujú F-205 + Category().
var categoryAdjacency = map[string][]string{
	"dns":     {"conn", "http5xx", "net"},
	"conn":    {"dns", "http5xx", "net"},
	"http5xx": {"dns", "conn", "net"},
	"net":     {"dns", "conn", "http5xx", "k8s"},
	"k8s":     {"net"},
	"auth":    nil,
	"certs":   nil,
	"generic": nil,
}

func adjacentCategory(a, b string) bool {
	for _, x := range categoryAdjacency[a] {
		if x == b {
			return true
		}
	}
	return false
}

// categoriesCompatible — priamo alebo cez jeden susedný hop (§2.2).
// Zachováva platné správanie pôvodného plošného súboru (dns/conn/http5xx/net
// navzájom priamo), pridáva dokumentom viazanú hranu k8s↔net (+1 hop).
func categoriesCompatible(a, b string) bool {
	if a == b {
		return true
	}
	if adjacentCategory(a, b) {
		return true
	}
	for _, m := range categoryAdjacency[a] {
		if adjacentCategory(m, b) {
			return true // jeden susedný hop a→m→b
		}
	}
	return false
}

// SharedHostOrIP — presná zhoda host/ip anchoru (typ+hodnota). Legacy L2
// predikát; L3 operative rozhodnutie je CorrelatedAnchorPair (typed
// adjacency nad rámec presnej zhody). Exportovaný pre externých používateľov
// predikatovej úrovne — ShouldMerge už priamo závisí od CorrelatedAnchorPair.
func SharedHostOrIP(a, b []domain.Anchor) bool {
	set := map[string]bool{}
	for _, x := range a {
		if x.Type == "host" || x.Type == "ip" {
			set[x.Type+":"+x.Value] = true
		}
	}
	for _, y := range b {
		if set[y.Type+":"+y.Value] {
			return true
		}
	}
	return false
}

// ipBase — IP bez portu (ipRe ukladá voliteľné „ip:port“; F-205 typový pár
// ip↔ip je nad IP entitou, port nie je súčasť entity).
func ipBase(v string) string {
	if i := strings.IndexByte(v, ':'); i >= 0 {
		return v[:i]
	}
	return v
}

// podNameRe — ReplicaSet pod name konvencia: <base>-<rs-hash 8-10>-<pod-suffix 5>.
// Podľa nej inferujeme k8s-pod z anchor hodnoty (k8sRe pri extrakcii stráca
// druh „pod“/„svc“ — FINGERPRINT_VERSION=3 zakazuje meniť výstup
// ExtractAnchors, preto heuristika na strane spotrebiteľa, nie v extraktore).
var podNameRe = regexp.MustCompile(`^(.+)-[a-z0-9]{8,10}-[a-z0-9]{5}$`)

// k8sPodBase — (ns, base, isPod): base = meno bez pod-suffixu; isPod = true
// pre ReplicaSet-menované pod mená. Pre not-pod hodnoty base = meno ako také
// (k8s konvencia: meno Service = meno Deployment = base podu).
func k8sPodBase(value string) (ns, base string, isPod bool) {
	name := value
	if i := strings.IndexByte(value, '/'); i >= 0 {
		ns, name = value[:i], value[i+1:]
	}
	if m := podNameRe.FindStringSubmatch(name); m != nil {
		return ns, m[1], true
	}
	return ns, name, false
}

// k8sPodSvcAdjacent — F-205 typový pár k8s-pod↔k8s-svc. Adjacent práve keď
// jeden anchor je pod-like a druhý svc-like (pod↔pod ani svc↔svc
// NEKORELUJE — F-205: „iné kombinácie nekorelujú“; pri tej istej hodnote
// ide o ten istý typ → false), namespace súhlasí (nesúhlasná ns = false;
// prázdna ns na jednej strane = neznámy namespace = konzervatívne false)
// a základné meno podu (Deployment prefix) = svc meno.
func k8sPodSvcAdjacent(a, b domain.Anchor) bool {
	nsA, baseA, podA := k8sPodBase(a.Value)
	nsB, baseB, podB := k8sPodBase(b.Value)
	if podA == podB {
		return false // pod↔pod alebo svc↔svc — mimo typu páru
	}
	if nsA != nsB {
		return false // vrátane „jedna strana nevie ns“ = neoveriteľné
	}
	return baseA == baseB
}

// inventoryLinks — true ak inventár host↔IP spája host anchor s ip anchorom
// (ktorýkoľvek smer). HostIPInventory = nil → false (degradácia W2, F-205).
func inventoryLinks(hostVal, ipVal string) bool {
	if HostIPInventory == nil {
		return false
	}
	ip := ipBase(ipVal)
	for _, h := range HostIPInventory(hostVal) {
		if ipBase(h) == ip {
			return true
		}
	}
	return false
}

// anchorsCorrelate — L3 pravidlo pre jednu dvojicu anchorov: typovo
// kompatibilný pár (host↔host, ip↔ip, ip↔host cez inventár, k8s-pod↔k8s-svc,
// proc↔proc).
// Jednotlivé páry sa v switch vylučujú podľa typu, preto každý case priamo
// vracia výsledok.
func anchorsCorrelate(x, y domain.Anchor) bool {
	switch {
	case x.Type == "host" && y.Type == "host":
		return x.Value == y.Value
	case x.Type == "ip" && y.Type == "ip":
		return ipBase(x.Value) == ipBase(y.Value)
	case x.Type == "host" && y.Type == "ip":
		return inventoryLinks(x.Value, y.Value)
	case x.Type == "ip" && y.Type == "host":
		return inventoryLinks(y.Value, x.Value)
	case x.Type == "k8s" && y.Type == "k8s":
		return k8sPodSvcAdjacent(x, y)
	case x.Type == anchorextract.ProcAnchorType && y.Type == anchorextract.ProcAnchorType:
		// CR-12 (#165): rovnaký biznis-proces producenta = istota identity;
		// rôzne procesy nikdy (flow = exkluzívna identita, cross-flow NE).
		return x.Value == y.Value
	}
	return false
}

// CorrelatedAnchorPair — operative L3 pravidlo: existuje typovo kompatibilný
// anchor pair (host↔host, ip↔ip, ip↔host cez inventár, k8s-pod↔k8s-svc,
// proc↔proc — #165).
// err:/svc: anchor sa NIKDY nepoužijú ako korelačný dôvod (over-merge guard).
func CorrelatedAnchorPair(a, b []domain.Anchor) bool {
	for _, x := range a {
		for _, y := range b {
			if anchorsCorrelate(x, y) {
				return true
			}
		}
	}
	return false
}

// activityGap — časová medzera medzi intervalmi aktivity problémov
// [FirstSeen, LastSeen]; prekrýv = 0. Porušený interval (LastSeen <
// FirstSeen) obranne normalizujeme. Chýbajúce časové údaje (nulové
// pečiatky testovacích fixtúr) tvoria degenerovaný interval [0,0] — dva
// takéto intervaly majú medzeru 0 (spätná kompatibilita), nulová verzus
// reálna aktivita je „veľmi ďaleko“ = nekorelujú (konzervatívne,
// under-merge).
func activityGap(p1, p2 domain.Problem) time.Duration {
	f1, l1 := p1.FirstSeen, p1.LastSeen
	f2, l2 := p2.FirstSeen, p2.LastSeen
	if l1.Before(f1) {
		l1 = f1
	}
	if l2.Before(f2) {
		l2 = f2
	}
	switch {
	case l2.Before(f1):
		return f1.Sub(l2)
	case l1.Before(f2):
		return f2.Sub(l1)
	default:
		return 0
	}
}

// ShouldMergeWithin — korelačné rozhodnutie s explicitným oknom (čisté,
// bez globálnych stavov): generic pravidlo + kompatibilná kategória +
// typový anchor pár + časové okno.
func ShouldMergeWithin(p1, p2 domain.Problem, window time.Duration) bool {
	if p1.Flow != p2.Flow && p1.Category == p2.Category && p1.Category == "generic" {
		return false
	}
	if !categoriesCompatible(p1.Category, p2.Category) {
		return false
	}
	if !CorrelatedAnchorPair(p1.Anchors, p2.Anchors) {
		return false
	}
	return activityGap(p1, p2) <= window
}

// ShouldMerge — rozhodnutie korelácie pre dva problémy (deterministické),
// aktívnym oknom CorrelationWindow (default 30 min, F-205). MERGE-ONLY:
// funkcia je len párový predikát — zlučovanie (union-find) nikde nerozdeľuje
// existujúce clustre.
func ShouldMerge(p1, p2 domain.Problem) bool {
	return ShouldMergeWithin(p1, p2, CorrelationWindow)
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
