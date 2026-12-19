package notify

import (
	"reflect"
	"testing"

	"github.com/InnovAIte-Slovakia/wp6-gnothective/internal/core/domain"
)

// TestAuthorityGoldenUnion — AK-501-2 zlatý test: app A vlastník X, app B
// vlastník Y, infra služba Z → {X, Y, Z} (dedup + sort).
func TestAuthorityGoldenUnion(t *testing.T) {
	cfg := AuthorityConfig{
		AIRecipients:    []string{"ai@example.com"},
		InfraRecipients: []string{"Z"},
		ServiceOwners: map[string]string{
			"appA": "X",
			"appB": "Y",
		},
		InfraCategories: []string{"k8s", "net"},
	}
	ctx := domain.NotificationContext{
		Services:         []string{"appA", "appB", "infra-svc"},
		MemberCategories: []string{"k8s"},
	}
	got := ResolveRecipients(ctx, cfg)
	want := []string{"X", "Y", "Z"}
	if !reflect.DeepEqual(got.Addresses, want) {
		t.Fatalf("union = %v, chcem %v", got.Addresses, want)
	}
	if !got.MultiService {
		t.Fatal("multi-service kopa musí mať príznak multi_service")
	}
}

func TestAuthorityAICategory(t *testing.T) {
	cfg := AuthorityConfig{
		AIRecipients: []string{"operator-a"},
		AIServices:   []string{"litellm", "agent"},
	}
	ctx := domain.NotificationContext{Services: []string{"litellm"}}
	got := ResolveRecipients(ctx, cfg)
	if !reflect.DeepEqual(got.Addresses, []string{"operator-a"}) {
		t.Fatalf("AI služba → %v, chcem [operator-a]", got.Addresses)
	}
	if got.MultiService {
		t.Fatal("jediný príjemca nie je multi-service")
	}
}

func TestAuthorityInfraCategory(t *testing.T) {
	cfg := AuthorityConfig{
		InfraRecipients: []string{"infra-team"},
		InfraCategories: []string{"k8s", "net"},
	}
	ctx := domain.NotificationContext{
		Services:         []string{"svc-unknown"},
		MemberCategories: []string{"net"},
	}
	got := ResolveRecipients(ctx, cfg)
	if !reflect.DeepEqual(got.Addresses, []string{"infra-team"}) {
		t.Fatalf("infra kategória → %v, chcem [infra-team]", got.Addresses)
	}
}

func TestAuthorityDedupSameOwner(t *testing.T) {
	cfg := AuthorityConfig{ServiceOwners: map[string]string{"a": "X", "b": "X"}}
	ctx := domain.NotificationContext{Services: []string{"a", "b"}}
	got := ResolveRecipients(ctx, cfg)
	if !reflect.DeepEqual(got.Addresses, []string{"X"}) {
		t.Fatalf("dedup = %v, chcem [X]", got.Addresses)
	}
	if got.MultiService {
		t.Fatal("dvakrát tá istá adresa nie je multi-service")
	}
}

func TestAuthorityEmptyUnionFallsBackToTarget(t *testing.T) {
	cfg := AuthorityConfig{} // žiadne mapovanie
	ctx := domain.NotificationContext{Services: []string{"unknown-svc"}}
	got := FinalRecipients(ctx, cfg, "fallback@example.com")
	if !reflect.DeepEqual(got.Addresses, []string{"fallback@example.com"}) {
		t.Fatalf("fallback = %v, chcem [fallback@example.com]", got.Addresses)
	}
}

func TestAuthorityEmptyUnionEmptyTarget(t *testing.T) {
	got := FinalRecipients(domain.NotificationContext{Services: []string{"x"}}, AuthorityConfig{}, "")
	if len(got.Addresses) != 0 {
		t.Fatalf("bez fallbacku má byť prázdno, dostal %v", got.Addresses)
	}
}

func TestAuthoritySortedDeterministic(t *testing.T) {
	cfg := AuthorityConfig{ServiceOwners: map[string]string{
		"a": "zeta", "b": "alpha", "c": "mike",
	}}
	ctx := domain.NotificationContext{Services: []string{"c", "a", "b"}}
	got := ResolveRecipients(ctx, cfg)
	want := []string{"alpha", "mike", "zeta"}
	if !reflect.DeepEqual(got.Addresses, want) {
		t.Fatalf("sort = %v, chcem %v", got.Addresses, want)
	}
}

func TestParseServiceOwners(t *testing.T) {
	m, err := ParseServiceOwners("orbit=orbit@example.com, litellm=operator-a@example.com")
	if err != nil {
		t.Fatalf("ParseServiceOwners: %v", err)
	}
	if m["orbit"] != "orbit@example.com" || m["litellm"] != "operator-a@example.com" {
		t.Fatalf("mapa = %v", m)
	}

	empty, err := ParseServiceOwners("")
	if err != nil || empty != nil {
		t.Fatalf("prázdny vstup má byť nil/nil, dostal %v/%v", empty, err)
	}

	for _, bad := range []string{"svc", "=addr", "svc=", "a=x,,b=y", "a=x,a=y"} {
		if _, err := ParseServiceOwners(bad); err == nil {
			t.Fatalf("%q: malo zlyhať", bad)
		}
	}
}

func TestAuthorityAIBeatsOwnerMap(t *testing.T) {
	cfg := AuthorityConfig{
		AIRecipients:  []string{"ai@x"},
		AIServices:    []string{"litellm"},
		ServiceOwners: map[string]string{"litellm": "someone@x"},
	}
	got := ResolveRecipients(domain.NotificationContext{Services: []string{"litellm"}}, cfg)
	if !reflect.DeepEqual(got.Addresses, []string{"ai@x"}) {
		t.Fatalf("AI má prednosť pred mapou: %v", got.Addresses)
	}
}

// TestAuthorityMultiAIRecipients — CSV AI recipienti: jedna AI služba, tri
// adresy → jeden e-mail s troma RCPT, NIE multi-service (predmet
// „multi-service" rezervovaný pre kopy cez viac vlastníckych tímov).
func TestAuthorityMultiAIRecipients(t *testing.T) {
	cfg := AuthorityConfig{
		AIRecipients: []string{"operator-a@example.com", "operator-b@example.com", "operator-c@example.com"},
		AIServices:   []string{"litellm"},
	}
	got := ResolveRecipients(domain.NotificationContext{Services: []string{"litellm"}}, cfg)
	want := []string{"operator-a@example.com", "operator-b@example.com", "operator-c@example.com"}
	if !reflect.DeepEqual(got.Addresses, want) {
		t.Fatalf("AI CSV recipienti = %v, chcem %v", got.Addresses, want)
	}
	if got.MultiService {
		t.Fatal("viac príjemcov z JEDNEJ služby nie je multi-service")
	}
}

// TestAuthorityMultiInfraRecipients — CSV infra recipienti, rovnaká sémantika:
// jedna nemapovaná služba v infra kategórii, dve adresy → oba, nie multi.
func TestAuthorityMultiInfraRecipients(t *testing.T) {
	cfg := AuthorityConfig{
		InfraRecipients: []string{"operator-a@example.com", "operator-b@example.com"},
		InfraCategories: []string{"k8s"},
	}
	ctx := domain.NotificationContext{Services: []string{"unknown-svc"}, MemberCategories: []string{"k8s"}}
	got := ResolveRecipients(ctx, cfg)
	if !reflect.DeepEqual(got.Addresses, []string{"operator-a@example.com", "operator-b@example.com"}) {
		t.Fatalf("infra CSV recipienti = %v", got.Addresses)
	}
	if got.MultiService {
		t.Fatal("infra bucket z jednej služby nie je multi-service")
	}
}

// TestAuthorityCSVPlusOwnerIsMulti — AI služba (2 CSV recipienti) + mapovaný
// vlastník inej služby = union 3 adries A príznak multi_service (dve služby,
// dva vlastnícke tímy — E5 sémantika zachovaná).
func TestAuthorityCSVPlusOwnerIsMulti(t *testing.T) {
	cfg := AuthorityConfig{
		AIRecipients:  []string{"ai1@example.com", "ai2@example.com"},
		AIServices:    []string{"litellm"},
		ServiceOwners: map[string]string{"orbit": "owner@example.com"},
	}
	got := ResolveRecipients(domain.NotificationContext{Services: []string{"litellm", "orbit"}}, cfg)
	want := []string{"ai1@example.com", "ai2@example.com", "owner@example.com"}
	if !reflect.DeepEqual(got.Addresses, want) {
		t.Fatalf("union = %v, chcem %v", got.Addresses, want)
	}
	if !got.MultiService {
		t.Fatal("kopa cez dve služby s rôznymi vlastníkmi je multi-service")
	}
}

// Generated/modified by AI Kilo, used model litellm/glm-5.3-flash
