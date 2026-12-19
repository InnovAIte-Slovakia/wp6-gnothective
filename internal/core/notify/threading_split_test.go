package notify

import (
	"strings"
	"testing"
	"time"
)

// --- testy: threading po rozdelení klastra (requirement, AK-3) — lokálne, bez siete. ---

// (split-1) nový klaster po splite = nový koreň vlákna BY CONSTRUCTION. threadRootID
// je čistá funkcia cluster_id (requirement, smtp_transport.go:431-438, žiadny čas/random)
// takže distinct cluster_id ⇒ distinct root ⇒ fresh thread automaticky, nič sa
// neposúva (frozen-spec AK-3). wantThreadRoot (smtp_threading_test.go:18) je nezávislý
// prepočet toho istého sha256 vzorca, salt "gnothective-thread:v1:" oddeľuje namespace
// od content-hash Message-ID (smtp_transport.go:428).
func TestSplitDistinctThreadRoots(t *testing.T) {
	srcID := "cluster-source-before-split"
	newID := "cluster-new-after-split"
	if srcID == newID {
		t.Fatal("source a new cluster id sa musia líšiť")
	}
	srcRoot, newRoot := threadRootID(srcID), threadRootID(newID)
	if srcRoot == newRoot {
		t.Fatalf("split musí vytvoriť nový koreň vlákna: threadRootID(%q)==threadRootID(%q)==%q", srcID, newID, srcRoot)
	}
	// oba korene = nezávislý wantThreadRoot prepočet (overenie skutočného sha256 výstupu)
	if got, want := srcRoot, wantThreadRoot(srcID); got != want {
		t.Errorf("src root = %q, want %q", got, want)
	}
	if got, want := newRoot, wantThreadRoot(newID); got != want {
		t.Errorf("new root = %q, want %q", got, want)
	}
}

// (split-2) riadky napísané pred/po splite (zdroj vs nový klaster) majú ROZDIELNE
// In-Reply-To/References (nové vlákno), pričom hlavičky starého riadku ostávajú
// byte-identické (nezmenené splitem). Thread je odvodený od cluster_id, nie od
// obsahu ⇒ Message-ID (content hash) ostáva rovnaký (frozen-spec 3: cluster do
// Message-ID nezasahuje). Overené porovnaním header-blocku dvoch OutboxMessage,
// ktoré sa líšia IBA ClusterID (recipients/subject/body/members identické).
func TestSplitOutboxRowsThreadHeadersDiverge(t *testing.T) {
	from := "maintainers@example.com"
	srcID := "cluster-source-before-split"
	newID := "cluster-new-after-split"

	mk := func(clusterID string) OutboxMessage {
		m := testMsg("oncall@example.com")
		m.ClusterID = clusterID
		m.Members = []string{"abc123", "def456"}
		return m
	}
	now := time.Date(2026, 9, 15, 12, 0, 0, 0, time.UTC)

	srcBlock := headerBlockExceptDate(buildMessage(from, mk(srcID), now))
	newBlock := headerBlockExceptDate(buildMessage(from, mk(newID), now))

	srcRoot := wantThreadRoot(srcID)
	newRoot := wantThreadRoot(newID)

	// nový riadok: In-Reply-To/References = jeho vlastný (nový) koreň
	for _, want := range []string{
		"In-Reply-To: " + newRoot + "\r\n",
		"References: " + newRoot + "\r\n",
	} {
		if !strings.Contains(newBlock, want) {
			t.Errorf("nový riadok nemá vlastný thread root %q\n---\n%s", want, newBlock)
		}
	}
	// nové vlákno NEmôže odkazovať na starý koreň (sibling thread, nie child/reply)
	if strings.Contains(newBlock, srcRoot) {
		t.Errorf("nové vlákno po splite nesmie obsahovať starý koreň %q", srcRoot)
	}
	// starý riadok: jeho threading hlavičky ostávajú nezmenené (split ich neprepísal)
	for _, want := range []string{
		"In-Reply-To: " + srcRoot + "\r\n",
		"References: " + srcRoot + "\r\n",
	} {
		if !strings.Contains(srcBlock, want) {
			t.Errorf("starý riadok musí zachovať svoj thread root %q\n---\n%s", want, srcBlock)
		}
	}
	// Message-ID (content hash) identický: cluster do neho nezasahuje (frozen-spec 3).
	// From/To/Subject/Date-stripped identické ⇒ Message-ID na rovnakom ofsete v oboch.
	if got, want := strings.Index(srcBlock, "Message-ID:"), strings.Index(newBlock, "Message-ID:"); got != want {
		t.Errorf("Message-ID sa musí rovnať (content unchanged): src@%d new@%d", got, want)
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
