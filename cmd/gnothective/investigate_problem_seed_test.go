// review finding (#218 nález 3/AK-3) — cmd adaptér: seed report.problem z E-02/E-03.
// Linkage: investigation nesie len problem_cluster_id (trigger neperzistuje
// triggering instance), preto sa vyberá deterministický reprezentant klastra
// (recurrence_count → first_seen → UUID). Testy overujú výber, soft-fail
// (repo chyba → nil bez paniky), digest fallback na shared_anchors a nakoniec
// perzistenciu problem objektu do report riadku (adapter persistence).
package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/agentloop"
	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/store"
)

func problemFixture(id pgtype.UUID, rec int32, first time.Time, anchors []byte) store.ProblemInstance {
	return store.ProblemInstance{
		ID: id, Fingerprint: "fp-" + id.String(), State: "active",
		FirstSeen: first, LastSeen: first, RecurrenceCount: rec,
		SeverityMedian: store.Text("high"), Anchors: anchors,
	}
}

func TestProblemContextForRepresentative(t *testing.T) {
	base := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	oldHigh := problemFixture(store.NewID(), 5, base, []byte(`[{"type":"svc","value":"api"}]`))
	newHigh := problemFixture(store.NewID(), 5, base.Add(2*time.Hour), []byte(`[{"type":"host","value":"node-a"},{"type":"svc","value":"api"}]`))
	lowRec := problemFixture(store.NewID(), 1, base.Add(3*time.Hour), []byte(`[{"type":"host","value":"node-z"}]`))

	clusterID := store.NewID()
	cl := &seedFakeClusters{
		cluster: store.ProblemCluster{ID: clusterID, Category: "k8s", SharedAnchors: []byte(`[{"type":"host","value":"cluster-node"}]`)},
		members: []store.ClusterMember{
			{ProblemInstanceID: oldHigh.ID},
			{ProblemInstanceID: newHigh.ID},
			{ProblemInstanceID: lowRec.ID},
		},
	}
	exec := &investigationExecutor{repos: store.Repos{
		Clusters: cl,
		Problems: &seedFakeProblems{byID: map[string]store.ProblemInstance{
			oldHigh.ID.String(): oldHigh,
			newHigh.ID.String(): newHigh,
			lowRec.ID.String():  lowRec,
		}},
	}}

	got := exec.problemContextFor(context.Background(), clusterID.String())
	if got == nil {
		t.Fatal("problemContextFor = nil, čakám reprezentanta")
	}
	if got.ID != newHigh.ID.String() {
		t.Fatalf("problem.id = %q, čakám %q (recurrence 5 + novší first_seen)", got.ID, newHigh.ID.String())
	}
	if got.Category != "k8s" || got.Severity != "high" || got.RecurrenceCount != 5 {
		t.Fatalf("problem seed = %+v, čakám category/severity/recurrence z reprezentanta", got)
	}
	if got.FirstSeen != newHigh.FirstSeen.UTC().Format(time.RFC3339) {
		t.Fatalf("first_seen = %q, čakám RFC3339 reprezentanta", got.FirstSeen)
	}
	if got.AnchorsDigest != "host:node-a,svc:api" {
		t.Fatalf("anchors digest = %q, čakám deterministický zoradený reprezentant", got.AnchorsDigest)
	}
}

func TestProblemContextForDigestFallsBackToClusterAnchors(t *testing.T) {
	rep := problemFixture(store.NewID(), 2, time.Now().UTC(), nil)
	clusterID := store.NewID()
	exec := &investigationExecutor{repos: store.Repos{
		Clusters: &seedFakeClusters{
			cluster: store.ProblemCluster{ID: clusterID, Category: "dns", SharedAnchors: []byte(`[{"type":"host","value":"node-x"}]`)},
			members: []store.ClusterMember{{ProblemInstanceID: rep.ID}},
		},
		Problems: &seedFakeProblems{byID: map[string]store.ProblemInstance{rep.ID.String(): rep}},
	}}
	got := exec.problemContextFor(context.Background(), clusterID.String())
	if got == nil || got.AnchorsDigest != "host:node-x" {
		t.Fatalf("digest = %+v, čakám fallback shared_anchors klastra", got)
	}
}

func TestProblemContextForSoftFail(t *testing.T) {
	clusterID := store.NewID()
	cases := []struct {
		name string
		exec *investigationExecutor
		in   string
	}{
		{
			name: "cluster repo chyba → nil",
			exec: &investigationExecutor{repos: store.Repos{
				Clusters: &seedFakeClusters{getErr: errors.New("db down")},
				Problems: &seedFakeProblems{},
			}},
			in: clusterID.String(),
		},
		{
			name: "members repo chyba → nil",
			exec: &investigationExecutor{repos: store.Repos{
				Clusters: &seedFakeClusters{listErr: errors.New("db down")},
				Problems: &seedFakeProblems{},
			}},
			in: clusterID.String(),
		},
		{
			name: "neplatné cluster UUID → nil",
			exec: &investigationExecutor{repos: store.Repos{
				Clusters: &seedFakeClusters{}, Problems: &seedFakeProblems{},
			}},
			in: "not-a-uuid",
		},
		{
			name: "prázdny klaster → nil",
			exec: &investigationExecutor{repos: store.Repos{
				Clusters: &seedFakeClusters{}, Problems: &seedFakeProblems{},
			}},
			in: clusterID.String(),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.exec.problemContextFor(context.Background(), tc.in); got != nil {
				t.Fatalf("problemContextFor = %+v, čakám nil (soft-fail)", got)
			}
		})
	}
}

func TestReportSinkPersistsProblem(t *testing.T) {
	repo := &fakeReportRepo{}
	sink := newReportSink(repo, &fakeEvidenceRepo{}, nil, nil, nilLogger())
	rep := agentloop.FinalReport{
		Problem: agentloop.Problem{
			ID:              "11111111-2222-3333-4444-555555555555",
			Title:           "problem instance: category=k8s; severity=high",
			Fingerprint:     "fp-k8s",
			Severity:        "high",
			FirstSeen:       "2026-10-01T12:00:00Z",
			RecurrenceCount: 7,
		},
		RootCause: agentloop.RootCause{Status: agentloop.StatusUnresolved, Confidence: 0.3},
	}
	if err := sink.Save(context.Background(), store.NewID().String(), rep); err != nil {
		t.Fatalf("Save: %v", err)
	}
	if repo.lastCreate == nil {
		t.Fatal("Create nevolaný")
	}
	var doc struct {
		Problem struct {
			ID          string `json:"id"`
			Title       string `json:"title"`
			Severity    string `json:"severity"`
			Recurrence  int32  `json:"recurrence_count"`
			FirstSeen   string `json:"first_seen"`
			Fingerprint string `json:"fingerprint"`
		} `json:"problem"`
	}
	if err := json.Unmarshal(repo.lastCreate.JSON, &doc); err != nil {
		t.Fatalf("report json: %v (%s)", err, repo.lastCreate.JSON)
	}
	if doc.Problem.ID != rep.Problem.ID || doc.Problem.Severity != "high" ||
		doc.Problem.Recurrence != 7 || doc.Problem.FirstSeen == "" || doc.Problem.Fingerprint != "fp-k8s" {
		t.Fatalf("report.json problem = %+v, čakám plný seed (AK-3 self-contained)", doc.Problem)
	}
	if !strings.Contains(doc.Problem.Title, "problem instance:") {
		t.Fatalf("problem.title = %q, čakám deterministické summary", doc.Problem.Title)
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/ornith-1.5
