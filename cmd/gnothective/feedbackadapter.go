// Feedback store-adaptér (requirement S1, implementation_plan.md).
//
// Jediné miesto, kde store.FeedbackRepository stretne api.InvestigationFeedbackStore
// seam (§4.5): api nepozná store, preto si seam deklaruje vlastný pohľad
// (Record signature: investigationID/subject/rating/correctedRootCause/note/evidence)
// a tento adaptér ho plní z pgx repository — rovnaký režim ako streamEventSourceAdapter
// (streamadapter.go) a investigationReadAdapter (readapi.go).
//
// Sekundárna zodpovednosť (requirement, frozen_spec S3/S4): po úspešnom zápise
// E-08 (investigation_feedback) adaptér viaže feedback na trvácu pamäť služby —
// keďže OBE cesty (API handleInvestigationFeedback aj GUI handleGUIInvestigationFeedback)
// volajú ten istý seam s.feedback.Record → tento adaptér, implementácia tu pokryje
// obe (overené: feedback.go:203 a gui_investigation.go:242 volajú s.feedback.Record).
// Mapovanie podľa ratingu:
//   - confirmed → known_pattern KANDIDÁT (E-09): pre každý distinktný fingerprint člena
//     kopy (GetBySignature dedup per fingerprint + dedup v množine; ak už existuje →
//     idempotentný no-op, ŽIADNY duplikát ani update). source=human_confirmed,
//     activated=false (S-07: aktivuje výhradne KnownPatternRepository.Activate, NIE
//     táto cesta — žiadna self-confirmation slučka), confidence=NULL (o dôvere
//     rozhodne človek až pri aktivácii), confirmed_by=subject. Policy: jeden kandidát
//     na distinktný fingerprint (nie „vyber dominantný"): je to ne-stratové a zodpovedá
//     to per-fingerprint fast-path matchingu (patternMatches porovnáva každý fingerprint
//     proti signatures), dedup ostáva čistý vďaka UNIQUE(pattern_signature).
//   - incorrect → correction_memory (000029) zápis: investigation_id, pattern_signature
//     (rovnaká fingerprint-rezolúcia, nullable — NULL ak sa reťazec nepodarí), category
//     (fallback, nullable), original_verdict=root_cause_status reportu,
//     corrected_verdict=CorrectedRootCause, correction_text=Note, evidence=surové bajty
//     (jsonbParam → nil dá '{}'), created_by=subject. incorrect VŽDY zapisuje (signál sa
//     nestratí), aj keď sa reťazec nepodarí (NULL hodnoty).
//   - partial → dokumentovaný čistý no-op (ani known_pattern, ani correction).
//
// Chybová politika: zápis E-08 je už commitnutý skôr, než začne linkage — zlyhanie
// reťazca (cluster missing a pod.) NEMÔŽE stratiť E-08 riadok. Pre confirmed je
// neúspešný hard-reťazec (investigation/cluster/members) 500 (E-08 ostáva, Warn log,
// fail-closed — operátor vidí chybu a skúsi to znova). Nepodarené mäkké články (report,
// jednotlivec problém) a nulový počet fingerprintov sú pre confirmed graceful no-op.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/api"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/triage"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

// pgtypeUUID / pgtypeText — lokálne aliasy pre čitateľnosť signatúr linkage
// helperov (iný dôvod ako kvalifikovaný zápis: krátke lokálne mená v signatúre,
// nie repetícia dlhého balíka po celom súbore — rovnaký režim ako inde v cmd).
type (
	pgtypeUUID = pgtype.UUID
	pgtypeText = pgtype.Text
)

// compile-time kontrakt: adaptér plní práve api.InvestigationFeedbackStore seam, nič viac.
var _ api.InvestigationFeedbackStore = (*investigationFeedbackStoreAdapter)(nil)

// investigationFeedbackStoreAdapter — mutovací seam InvestigationFeedbackStore nad
// pgx FeedbackRepository (E-08, migration 000009). Handler terminál overuje sám
// (s.investigations.GetInvestigation), takže adaptér len zapisuje (Create) —
// „declaring only what the handler uses" (§4.5). Navyše po zápise E-08
// viaže feedback na trvácu pamäť (known_pattern kandidát / correction memory) cez
// store.Repos (repos.KnownPatterns/CorrectionMemory/Clusters/Problems/Investigations/
// Reports) — jediný kompozičný koreň, kde store stretne api seam (§4.5).
type investigationFeedbackStoreAdapter struct {
	fb    store.FeedbackRepository
	repos store.Repos
	now   func() time.Time
}

// newInvestigationFeedbackStoreAdapter — zostaví adaptér nad store.Repos (S3/S4
// linkage potrebuje KnownPatterns/CorrectionMemory/Clusters/Problems/Investigations/
// Reports; repos.Feedback je vždy nenulový, NewRepos ho montuje vždy, repos.go:119),
// takže guard nepotrebný — rovnaký predpoklad ako ostatné readapi adaptéry.
func newInvestigationFeedbackStoreAdapter(repos store.Repos) *investigationFeedbackStoreAdapter {
	return &investigationFeedbackStoreAdapter{fb: repos.Feedback, repos: repos, now: time.Now}
}

// Record — api-typ FeedbackRequest → store.InvestigationFeedback + Create (E-08),
// potom linkage feedbacku na trvácu pamäť podľa ratingu (S4).
// ID si generuje sám (store.NewID, UUIDv7 — §5, nie DB default, decision record)
// rovnaký precedens ako všetky ostatné Create v store. corrected_root_cause a note
// sú nullable text (store.NullText pre prázdne), evidence ide ako surové jsonb bajty,
// created_by = OIDC subject operátora. Signatúra prijíma FeedbackRequest celok
// (sonar go:S107, #89 režim) — polia rozbalí hneď do lokálnych mien, mapping row-by-row
// identický.
func (a *investigationFeedbackStoreAdapter) Record(ctx context.Context, req api.FeedbackRequest) *api.FeedbackError {
	investigationID, subject, rating := req.InvestigationID, req.Subject, req.Rating
	correctedRootCause, note, evidence := req.CorrectedRootCause, req.Note, req.Evidence
	invID, err := store.ParseUUID(investigationID)
	if err != nil {
		// Obranná vrstva: handler už overil existenciu + terminál cez GetInvestigation
		// (čo kanonický UUID vyžaduje), takže sem padne len teoreticky. Neplatné ID
		// = neexistujúca investigácia (404), nie 500 (nezakrývame „zlé ID" za internal).
		return api.NewFeedbackNotFound()
	}
	fb := store.InvestigationFeedback{
		ID:                 store.NewID(),
		InvestigationID:    invID,
		Rating:             rating,
		CorrectedRootCause: store.NullText(),
		Note:               store.NullText(),
		Evidence:           evidence,
		CreatedBy:          subject,
		CreatedAt:          a.now(),
	}
	if correctedRootCause != "" {
		fb.CorrectedRootCause = store.Text(correctedRootCause)
	}
	if note != "" {
		fb.Note = store.Text(note)
	}
	if err := a.fb.Create(ctx, fb); err != nil {
		// store.ErrNotFound = FK porušenie (investigácia medzitým zmizla, race);
		// iná DB chyba = internal (500, detail skrytý, fail-closed).
		if errors.Is(err, store.ErrNotFound) {
			return api.NewFeedbackNotFound()
		}
		return api.NewFeedbackInternal()
	}
	// E-08 riadok je commitnutý. Teraz linkage na trvácu pamäť (S4) — táto cesta
	// platí pre API aj GUI (obe volajú s.feedback.Record → tento adaptér). Zlyhanie
	// linkage NEMÔŽE stratiť už zapísaný E-08 riadok: surfíme ho ako 500 (fail-closed,
	// operátor skúsi znova) a detail logujeme (Warn), nie do client odpovede.
	if lerr := a.linkFeedbackToMemory(ctx, invID, rating, subject, correctedRootCause, note, evidence); lerr != nil {
		slog.Warn("feedback: linkage na trvácu pamäť zlyhala; E-08 riadok zostal zapísaný",
			"investigation", invID.String(), "rating", rating, "subject", subject, "err", lerr)
		return api.NewFeedbackInternal()
	}
	return nil
}

// linkFeedbackToMemory — rozvetvenie linkage podľa ratingu (S4). Vráti chybu len
// keď sa má linkage surfíť ako 500 (E-08 už zapísaný); inak nil.
func (a *investigationFeedbackStoreAdapter) linkFeedbackToMemory(ctx context.Context, invID pgtypeUUID, rating, subject string, correctedRootCause, note string, evidence []byte) error {
	switch rating {
	case "confirmed":
		return a.linkConfirmed(ctx, invID, subject)
	case "incorrect":
		return a.linkIncorrect(ctx, invID, subject, correctedRootCause, note, evidence)
	case "partial":
		// Dokumentovaný čistý no-op: partial = ani known_pattern, ani correction
		// (frozen_spec: „partial → clean, documented skip"). Žiadny DB zápis.
		return nil
	default:
		// rating už overil handler proti feedbackRatings enumu; sem padne len
		// obranne. Nepoznaný rating = žiadna linkage (nie 500 za neznámu doménu).
		return nil
	}
}

// linkConfirmed — confirmed → known_pattern kandidát (E-09) pre každý distinktný
// fingerprint člena kopy. S-07: activated=false, source=human_confirmed, confidence
// NULL, aktivuje výhradne KnownPatternRepository.Activate (NIE táto cesta).
func (a *investigationFeedbackStoreAdapter) linkConfirmed(ctx context.Context, invID pgtypeUUID, subject string) error {
	c := a.resolveFeedbackContext(ctx, invID)
	// Hard-reťazec pre confirmed: bez investigácie/klastra/zoznamu členov nedokážem
	// vytvoriť kandidáta (category je NOT NULL, signature vyžaduje fingerprint).
	if !c.invOK || !c.clusterOK || !c.membersOK {
		return fmt.Errorf("confirmed linkage: reťazec investigácia/klaster/členovia neprístupný (inv=%v cluster=%v members=%v)",
			c.invOK, c.clusterOK, c.membersOK)
	}
	resolution := firstNonEmpty(c.rootStatus, c.rootMarkdown) // resolution NOT NULL → "" je prípustné
	seen := map[string]bool{}
	for _, sig := range c.fingerprints {
		if seen[sig] {
			continue // dedup v množine (viac členov s tým istým fingerprintom)
		}
		seen[sig] = true
		// Idempotencia: ak fingerprint už existuje ako známy vzor → no-op, ŽIADNY
		// duplikát ani update (GetBySignature = exaktná rovnosť, requirement semantika).
		if _, gerr := a.repos.KnownPatterns.GetBySignature(ctx, sig); gerr == nil {
			continue
		} else if !errors.Is(gerr, store.ErrNotFound) {
			// Iná chyba GetBySignature (nie „neexistuje") = reálny problém reťazca.
			return fmt.Errorf("confirmed linkage: known_pattern GetBySignature: %w", gerr)
		}
		p := store.KnownPattern{
			ID:               store.NewID(),
			PatternSignature: sig,
			Category:         c.category,
			Resolution:       resolution,
			Confidence:       store.NullF8(), // dôveru určí človek až pri aktivácii (S-07)
			Source:           triage.SourceHumanConfirmed,
			Activated:        false, // S-07: NIKDY neaktivuj z feedback cesty
			ConfirmedBy:      store.Text(subject),
			CreatedAt:        a.now(),
			UpdatedAt:        a.now(),
		}
		if cerr := a.repos.KnownPatterns.Create(ctx, p); cerr != nil {
			return fmt.Errorf("confirmed linkage: known_pattern create: %w", cerr)
		}
	}
	return nil // vrátane graceful no-op ak sa nepodaril žiadny fingerprint
}

// linkIncorrect — incorrect → correction_memory (000029) zápis. incorrect VŽDY
// zapisuje (korekčný signál sa nesmie stratiť); signature/category/original_verdict
// sú best-effort (NULL ak sa reťazec nepodarí). Jediná chyba = ak samotný Create
// zlyhá (vtedy 500, E-08 ostáva).
func (a *investigationFeedbackStoreAdapter) linkIncorrect(ctx context.Context, invID pgtypeUUID, subject, correctedRootCause, note string, evidence []byte) error {
	c := a.resolveFeedbackContext(ctx, invID) // všetky články best-effort (soft)
	sig := store.NullText()
	if len(c.fingerprints) > 0 {
		sig = store.Text(c.fingerprints[0]) // dominantný/prvý fingerprint; NULL ak žiadny
	}
	category := store.NullText()
	if c.category != "" {
		category = store.Text(c.category) // category fallback (nullable v correction_memory)
	}
	cm := store.CorrectionMemory{
		ID:               store.NewID(),
		InvestigationID:  invID,
		PatternSignature: sig,
		Category:         category,
		OriginalVerdict:  optTextStr(c.rootStatus), // root_cause_status reportu v čase feedbacku
		CorrectedVerdict: optTextStr(correctedRootCause),
		CorrectionText:   optTextStr(note),
		Evidence:         evidence, // jsonbParam (nil → '{}') rieši store.Create
		CreatedBy:        subject,
		CreatedAt:        a.now(),
	}
	if err := a.repos.CorrectionMemory.Create(ctx, cm); err != nil {
		return fmt.Errorf("incorrect linkage: correction_memory create: %w", err)
	}
	return nil
}

// resolveFeedbackContext — best-effort rezolúcia „typu" investigácie z reťazca
// investigation → problem_cluster → shared_anchors/members → problem_instance
// fingerprint (+ report root_cause). Všetky články sú mäkké (neúspech = prázdne
// hodnoty + false flag, nie chyba): caller rozhodne či je neúspech hard (confirmed)
// alebo tolerantný (incorrect).
func (a *investigationFeedbackStoreAdapter) resolveFeedbackContext(ctx context.Context, invID pgtypeUUID) feedbackContext {
	var fc feedbackContext
	inv, ierr := a.repos.Investigations.Get(ctx, invID)
	if ierr != nil {
		return fc // investigácia neprístupná → všetky flagy false
	}
	fc.invOK = true
	fc.clusterID = inv.ProblemClusterID
	if cl, cerr := a.repos.Clusters.Get(ctx, inv.ProblemClusterID); cerr == nil {
		fc.clusterOK = true
		fc.category = cl.Category
	}
	if members, merr := a.repos.Clusters.ListMembers(ctx, inv.ProblemClusterID); merr == nil {
		fc.membersOK = true
		fc.fingerprints = a.distinctFingerprints(ctx, members)
	}
	if rep, rerr := a.repos.Reports.GetByInvestigation(ctx, invID); rerr == nil {
		fc.reportOK = true
		fc.rootStatus = rep.RootCauseStatus
		fc.rootMarkdown = rep.Markdown
	}
	return fc
}

// distinctFingerprints — distinktné neprázdne fingerprinty členov (v poradí prvého
// výskytu). Get jednotlivého člena je best-effort: neúspešný člen sa preskočí.
func (a *investigationFeedbackStoreAdapter) distinctFingerprints(ctx context.Context, members []store.ClusterMember) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range members {
		p, err := a.repos.Problems.Get(ctx, m.ProblemInstanceID)
		if err != nil {
			continue
		}
		fp := strings.TrimSpace(p.Fingerprint)
		if fp == "" || seen[fp] {
			continue
		}
		seen[fp] = true
		out = append(out, fp)
	}
	return out
}

// feedbackContext — výsledok resolveFeedbackContext (per-zdroj ok-flagy + rezolúcia).
type feedbackContext struct {
	clusterID    pgtypeUUID
	invOK        bool
	clusterOK    bool
	membersOK    bool
	reportOK     bool
	category     string
	fingerprints []string
	rootStatus   string
	rootMarkdown string
}

// firstNonEmpty — prvý neprázdny reťazec (resolution fallback: root_cause_status
// → markdown → "").
func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// optTextStr — neprázdny reťazec → store.Text, inak NULL (pre nullable stĺpce
// correction_memory: original_verdict/corrected_verdict/correction_text).
// Poznámka: iný optText(*string) je v muterules.go (wildcard semantika, D6) —
// tu pracujeme s obyčajným stringom, preto vlastná verzia (nie kolízny názov).
func optTextStr(s string) pgtypeText {
	if strings.TrimSpace(s) != "" {
		return store.Text(s)
	}
	return store.NullText()
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
