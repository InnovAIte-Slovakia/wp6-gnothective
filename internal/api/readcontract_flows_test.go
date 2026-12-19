// Regresné testy D9/D10 (migrácia GET /api/v1/flows + /{name} na ETag)
// — requirement, D15.
//
// Flows SLÚŽI od requirement a functest (cmd/gnothective/functest, e2e tag) na ne
// pýcha konkrétne polia. Migrácia pridala ETag, NESMIE zmeniť vyžarovaný
// tvar odpovede — preto tu pinujeme množiny kľúčov a stabilitu bajtov.
// ETag navyše musí byť obsahový (snapshot hash), nie časový/per-proces:
// dve nezávislé montáže toho istého inventára musia dať TENTO ISTÝ validátor,
// inak 304 na viacerých replikách klame.
package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestFlowsListWireShapeUnchangedByETagMigration — requirement množiny kľúčov
// (envelope aj položka) po migrácii NEZMENENÉ; žiadny ETag-uniká do tela.
func TestFlowsListWireShapeUnchangedByETagMigration(t *testing.T) {
	srv := newServerWith(sampleInventory())
	rec := do(t, srv, http.MethodGet, "/api/v1/flows")
	env := decodeEnvelope(t, rec)

	ctWantKeys(t, "flows envelope (D9 byte-compat)", env,
		"items", "next_cursor", "total_estimate", "_links")
	ctWantKeys(t, "flows _links", ctLinks(t, env), "self")

	node := ctItem(t, env, 2)
	if node["name"] != "prometheus_node_health" {
		t.Fatalf("položka = %v, want node_health na pozícii 2 (name ASC)", node["name"])
	}
	ctWantKeys(t, "flows item (D9 byte-compat)", node,
		"name", "flow_type", "category", "state", "muted", "events",
		"first_seen", "last_seen", "last_fingerprint", "trend", "_links")

	silent := ctItem(t, env, 0)
	ctWantKeys(t, "flows item bez časov", silent,
		"name", "flow_type", "category", "state", "muted", "events", "trend", "_links")

	if body := rec.Body.String(); body == "" {
		t.Fatal("prázdne telo")
	}
	// validátor patrí do hlavičky: objavil by sa v tele, išlo by o druhý
	// zdroj pravdy (a zmenu kontraktu).
	var probe map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &probe); err != nil {
		t.Fatal(err)
	}
	for k := range probe {
		if k == "etag" || k == "ETag" {
			t.Errorf("ETag unikol do tela ako pole %q", k)
		}
	}
}

// TestFlowsListBodyBytesAreStable — dva rovnaké GETy bez prostredného
// stavu: bajty musia byť totožné (inak by ETag nemohol byť ich hashom).
func TestFlowsListBodyBytesAreStable(t *testing.T) {
	f := sampleInventory()
	first := do(t, newServerWith(f), http.MethodGet, "/api/v1/flows?limit=2")
	second := do(t, newServerWith(f), http.MethodGet, "/api/v1/flows?limit=2")
	if first.Body.String() != second.Body.String() {
		t.Errorf("telo nie je deterministické:\n%s\n%s", first.Body.String(), second.Body.String())
	}
	if a, b := ctWantStrongETag(t, first), ctWantStrongETag(t, second); a != b {
		t.Errorf("rovnaké telo musí mať rovnaký ETag: %q vs %q", a, b)
	}
}

// TestFlowsETagIsContentNotProcessScoped — snapshot hash je obsahový:
// nezávislé montáže toho istého inventára dajú ten istý validátor
// (žiadne per-proces semeno, žiadne hodiny — inak by 304 na druhej
// replike odmietalo platný klientský validátor).
func TestFlowsETagIsContentNotProcessScoped(t *testing.T) {
	f := sampleInventory()
	a := ctWantStrongETag(t, do(t, newServerWith(f), http.MethodGet, "/api/v1/flows"))
	b := ctWantStrongETag(t, do(t, newServerWith(sampleInventory()), http.MethodGet, "/api/v1/flows"))
	if a != b {
		t.Errorf("rovnaký inventár v dvoch montážach = %q vs %q, want zhoda", a, b)
	}

	changing := sampleInventory()
	changing.recs[0].Events = 999
	if other := ctWantStrongETag(t, do(t, newServerWith(changing), http.MethodGet, "/api/v1/flows")); other == a {
		t.Error("zmena inventára MUSÍ zmeniť snapshot ETag")
	}

	if filtered := ctWantStrongETag(t, do(t, newServerWith(f), http.MethodGet, "/api/v1/flows?category=prometheus")); filtered == a {
		t.Error("iný filter = iná reprezentácia = iný ETag")
	}
}

// TestFlowsETagConditionalGETBothOps — D13 na oboch flows opoch: 304
// opakuje hlavičku a nesie prázdne telo; odlišný If-None-Match vracia
// ten istý obsah.
func TestFlowsETagConditionalGETBothOps(t *testing.T) {
	srv := newServerWith(sampleInventory())
	for _, target := range []string{"/api/v1/flows", "/api/v1/flows/prometheus_node_health"} {
		rec := do(t, srv, http.MethodGet, target)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d", target, rec.Code)
		}
		etag := ctWantStrongETag(t, rec)
		body := rec.Body.String()

		ctWant304(t, srv, target, etag, etag)
		ctWant304(t, srv, target, "*", etag)

		other := ctDo(t, srv, http.MethodGet, target, map[string]string{"If-None-Match": `"starý"`})
		if other.Code != http.StatusOK || other.Body.String() != body {
			t.Errorf("GET %s s nezhodným INM: %d, obsah sa zmenil", target, other.Code)
		}
		// (videt TestFlowsPagingAndDetailETagScope — iný ETag pre list
		// so stránkovaním, detail stránkovanie nepozná)
	}
}

// TestFlowsPagingAndDetailETagScope — stránkovaná odpoveď je iná
// reprezentácia (iná strana, iný kľúč rozsahu) ako celá kolekcia, takže
// validátory sa nesmie zhodovať. Detail jedného zdroja naopak stránkovacie
// parametre nepozná: ?limit= nemení reprezentáciu ani ETag.
func TestFlowsPagingAndDetailETagScope(t *testing.T) {
	srv := newServerWith(sampleInventory())

	full := ctWantStrongETag(t, do(t, srv, http.MethodGet, "/api/v1/flows"))
	paged := do(t, srv, http.MethodGet, "/api/v1/flows?limit=2")
	if paged.Code != http.StatusOK {
		t.Fatalf("stránkovaný GET = %d", paged.Code)
	}
	if ctWantStrongETag(t, paged) == full {
		t.Error("GET /flows?limit=2 zdieľa ETag s celou kolekciou")
	}

	detail := do(t, srv, http.MethodGet, "/api/v1/flows/prometheus_node_health")
	if detail.Code != http.StatusOK {
		t.Fatalf("GET detail = %d", detail.Code)
	}
	base := ctWantStrongETag(t, detail)
	baseBody := detail.Body.String()

	ignored := do(t, srv, http.MethodGet, "/api/v1/flows/prometheus_node_health?limit=2&category=prometheus")
	if ignored.Code != http.StatusOK {
		t.Fatalf("detail s ignored parametrom = %d", ignored.Code)
	}
	if got := ctWantStrongETag(t, ignored); got != base {
		t.Errorf("detail ETag so stránkovacím parametrom = %s, want %s (jedno telo, jeden validátor)", got, base)
	}
	if ignored.Body.String() != baseBody {
		t.Error("detail telo sa parametrom zmenilo")
	}
}

// TestFlowDetailWireShapeAfterMigration — D10: profil si drží requirement kľúče.
func TestFlowDetailWireShapeAfterMigration(t *testing.T) {
	rec := do(t, newServerWith(sampleInventory()), http.MethodGet, "/api/v1/flows/prometheus_node_health")
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	ctWantKeys(t, "flow detail (byte-compat)", body,
		"name", "flow_type", "category", "state", "muted", "events",
		"first_seen", "last_seen", "last_fingerprint", "trend", "_links")
	if body["name"] != "prometheus_node_health" {
		t.Errorf("name = %v", body["name"])
	}
	ctWantKeys(t, "flow detail _links", body["_links"].(map[string]any), "self")
	ctWantStrongETag(t, rec)
}

// TestFlowsETagTracksMergedAckState — GET /flows zlučuje inventár ∪ ack
// stav; posun v ack stavu je zmena reprezentácie a musí meniť validátor
// (inak by operátor videl zamrznutý mute stav).
func TestFlowsETagTracksMergedAckState(t *testing.T) {
	inv, reader := mergedFixture()
	srv := newAckServer(inv, reader, nil)
	target := "/api/v1/flows"
	before := ctWantStrongETag(t, do(t, srv, http.MethodGet, target))

	node := ctItem(t, decodeEnvelope(t, do(t, srv, http.MethodGet, target)), 3)
	if node["muted"] != true || node["ack_state"] != "acknowledged_noise" {
		t.Fatalf("ack zlúčenie sa neobjavilo vo wire tvare: %v", node)
	}

	reader.upsert(domain.FlowAckRecord{
		Flow: "prometheus_node_health", State: domain.FlowAckActive, TTLHours: 24,
		ExpiresAt: at(120), AckedAt: testT0, LastReason: "rearmed",
	})
	if after := ctWantStrongETag(t, do(t, srv, http.MethodGet, target)); after == before {
		t.Error("zmena ack stavu MUSÍ zmeniť ETag inventára")
	}
	ctWant304(t, srv, target, ctETagOf(t, srv, target), ctETagOf(t, srv, target))
}

// Generated/modified by AI Kilo, used model litellm/ornith-1.5
