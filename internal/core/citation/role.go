package citation

// review finding — jediná taxonómia ROLY dôkazu.
//
// PREČO: pred #264 existovalo päť množín (absence.all, absence.conclusive,
// absence.seeds, absence.toolErrors + gate-verified os) a sedem predikátov,
// z ktorých každý interpretoval „čo tento riadok je" po svojom. Tento súbor
// je JEDINÝ klasifikačný core payload vrstvy: ostatné konzumenti (cmd adaptér,
// qualityreplay mirror) z neho robia projekcie, nie druhý výklad.
//
// DVOJVRSTVOVÝ MODEL:
//  1. PayloadRoleOf — payload identita riadku (raw_result + kontext query):
//     META / ERROR / ABSENCE_STRONG / ABSENCE_WEAK / POSITIVE. Je to čistá
//     deterministická funkcia; žiadne I/O, žiadny LLM.
//  2. ResolveRole — resolver-level kompozícia pozície a verifikácie:
//     META/ERROR ostávajú sebou; ABSENCE_* ostávajú sebou len ak sú
//     gate-verifikované (inak UNVERIFIED); POSITIVE → SUPPORT/COUNTER podľa
//     pozície v eliminated_by, inak (bez verifikácie) UNVERIFIED.
//
// PROJEKCIE STARÝCH MNOŽÍN (bajtová parita do #266):
//   - absence.all        = riadky s rolou ABSENCE_STRONG ∪ ABSENCE_WEAK
//   - absence.conclusive = riadky s rolou ABSENCE_STRONG
//   - absence.seeds      = riadky s rolou META
//   - absence.toolErrors = riadky s rolou ERROR
//   - gate-verified os    = NEZMENENÁ (gateVerifiedEvidenceIDs); role ju len
//     čítajú pri ResolveRole, nikdy neprodukujú
//
// MAPOVANIE ABSENCE KIND → ROLA: konkluzívne triedy
// (falsifies_existence/closed_world/falsifies_observable_behavior) →
// ABSENCE_STRONG; nekonkluzívne (vacuous, partial) → ABSENCE_WEAK. Kind aj
// reason sa vracajú VERBATIM (sú súčasťou verejného kontraktu
// report.absence_kinds[] a vstupujú do repair promptu — nemenia sa).
//
// PRECEDENCIA: META → ERROR → ABSENCE_* → POSITIVE. META je pred ERROR, lebo
// seed riadok je kontext, nie dôkaz (korpusy dnes nemajú prekryv: 0 seed
// riadkov s tool_error obálkou ani s absence payloadom — merané vo #264).

import (
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
)

// PayloadRoleOf — jediná klasifikácia payload vrstvy (review finding).
// Vstup je uložený raw_result + kontext riadku (tool, query), index pozitívnych
// dôkazov investigácie a text hypotézy, ktorá riadok cituje ("" = bez
// hypotézy). Výstup je rola payloadu + trieda absencie + reason (kind/reason
// prázdne pre META/ERROR/POSITIVE). Interné helpers (IsCitableEmpty,
// IsEmptyEvidence, IsAbsenceLike, BuildAbsenceContext, ClassifyAbsence,
// IsConclusiveAbsenceKind, IsToolErrorEnvelope) ostávajú jediným zdrojom
// klasifikačnej logiky — táto funkcia ich len skladá v produkčnom poradí.
func PayloadRoleOf(raw []byte, tool, query string, ix *AbsenceEvidenceIndex, hypothesisText string) (agentloop.Role, AbsenceKind, string) {
	if tool == agentloop.ClusterContextSeedTool {
		// Pred-seednutý kontext (META) — nikdy dôkaz o svete, nikdy
		// podloženie survivora ani eliminácie.
		return agentloop.RoleMeta, AbsenceNone, ""
	}
	if IsToolErrorEnvelope(raw) {
		// Zlyhanie nástroja nehovorí o svete — ERROR, nie absencia.
		return agentloop.RoleError, AbsenceNone, ""
	}
	// #274 (review finding): meraná baseline hlavička + kanonické absence telo je
	// absencia S POROVNANÍM. verdict_hint=COUNTER ostáva POZITÍVNY dôkaz —
	// kontrolné okno overuje formuláciu dotazu (N>0) a incidentné okno je
	// meraná nula s významnou odchýlkou („0 of N s overeným N", #274 Zadanie 1;
	// review finding #269 pin: resolver ho v eliminated_by mapuje na COUNTER rolu, takže
	// smie podložiť elimináciu). SUPPORT (žiadny významný rozdiel) ani `none`
	// (neporovnateľné — chýba overené N) absenciu nepodopierajú → SLABÁ
	// absencia: taká eliminácia nesmie refutovať rivala pre PROVEN
	// (#274 Zadanie 2/3).
	if verdict, ok := absenceMeasuredHeadBody(raw); ok && verdict != absenceBaselineVerdictCounter {
		return agentloop.RoleAbsenceWeak, AbsencePartial, absenceMeasuredWeakReason(verdict)
	}
	unflagged := IsAbsenceLike(string(raw))
	if !IsCitableEmpty(raw) && !IsEmptyEvidence(raw) && !unflagged {
		// review finding: FAIL-CLOSED DEFAULT pre neregistrované rodiny.
		// Negácia/prázdnota bez kanonického tvaru a bez merateľného obsahu nie
		// je pozitívny dôkaz — je slabá absencia (partial), ktorá nikdy
		// nepodloží elimináciu ani PROVEN. Pred #244 taký text prešiel ako
		// POSITIVE a survivor s jediným takýmto dôkazom dosiahol PROVEN
		// (probe P8h: zabbix „no data found for host …"). Heuristika je
		// zdieľaná gate aj adjudikáciou — jeden výklad, obe vrstvy.
		if IsUnclassifiedAbsenceText(raw) {
			return agentloop.RoleAbsenceWeak, AbsencePartial, AbsenceReasonUnclassifiedAbsenceText
		}
		// Reálny obsah — pozitívny dôkaz pred resolver kompozíciou.
		return agentloop.RolePositive, AbsenceNone, ""
	}
	var index AbsenceEvidenceIndex
	if ix != nil {
		index = *ix
	}
	kind, reason := ClassifyAbsence(raw, BuildAbsenceContext(raw, tool, query, hypothesisText, index))
	if IsConclusiveAbsenceKind(kind) {
		return agentloop.RoleAbsenceStrong, kind, reason
	}
	return agentloop.RoleAbsenceWeak, kind, reason
}

// absenceMeasuredWeakReason — #274 (review finding): reason marker slabej meranej
// absencie podľa verdict_hint (SUPPORT = neinformatívne porovnanie, `none` =
// žiadna porovnateľná séria). Rolový core tak nesie presnú diagnózu pre
// report.absence_kinds[] aj pre kill-krok adjudikátora.
func absenceMeasuredWeakReason(verdict string) string {
	if verdict == absenceBaselineVerdictSupport {
		return absenceReasonBaselineNotSignificant
	}
	return absenceReasonBaselineNotComparable
}

// ResolveRole — resolver-level kompozícia roly (review finding). Vstup je
// payload rola z PayloadRoleOf, pozícia (citedAsCounter = ID je v eliminated_by
// niektorej hypotézy) a gate-verifikácia (verified = ID je v gateVerified
// množine). Výsledok je rola pre konzumentov (riadok→rola view); RolePositive
// sa NIKDY nevráti — je to interná payload hodnota.
func ResolveRole(payload agentloop.Role, citedAsCounter, verified bool) agentloop.Role {
	switch payload {
	case agentloop.RoleMeta, agentloop.RoleError:
		return payload
	case agentloop.RoleAbsenceStrong, agentloop.RoleAbsenceWeak:
		if verified {
			return payload
		}
		return agentloop.RoleUnverified
	case agentloop.RolePositive:
		if !verified {
			return agentloop.RoleUnverified
		}
		if citedAsCounter {
			return agentloop.RoleCounter
		}
		return agentloop.RoleSupport
	default:
		// Neznáma payload hodnota sa neprekladá na novú rolu (žiadna invencia).
		return payload
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
