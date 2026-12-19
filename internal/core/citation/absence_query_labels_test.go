package citation

// E5 (review finding addendum S4): parser label kľúčov zo selectora —
// edge cases podľa specu (literal, regex, negovaný, prázdna hodnota, bez
// matcherov, viac blokov) + determinizmus.

import (
	"slices"
	"testing"
)

// TestAbsenceQueryLabelKeys — kľúče sa zbierajú pre všetky operátory, hodnoty
// sa ignorujú; poradie = prioritné labely (kotvové poradie), zvyšok abecedne.
func TestAbsenceQueryLabelKeys(t *testing.T) {
	cases := []struct {
		name  string
		query string
		want  []string
	}{
		{
			name:  "literal matcher — priorita kotiev, zvyšok abecedne",
			query: `{service_name="litellm", level="error"}`,
			want:  []string{"service_name", "level"},
		},
		{
			name:  "regex matcher — kľúč sa berie aj s regex hodnotou",
			query: `{app=~"front.*"}`,
			want:  []string{"app"},
		},
		{
			name:  "negované matchery (!= a !~)",
			query: `{namespace!="kube-system", pod!~"tmp-.*"}`,
			want:  []string{"pod", "namespace"},
		},
		{
			name:  "prázdna hodnota matcheru — kľúč sa stále hľadá",
			query: `{service_name=""}`,
			want:  []string{"service_name"},
		},
		{
			name:  "neznáme labely abecedne za prioritnými",
			query: `{zzeta="1", alpha="2", service_name="3"}`,
			want:  []string{"service_name", "alpha", "zzeta"},
		},
		{
			name:  "metric-query wrapper okolo selectora",
			query: `sum(count_over_time({service_name="x"} |= "err" [5m]))`,
			want:  []string{"service_name"},
		},
		{
			name:  "viac selector blokov — deduplikácia",
			query: `{app="a"} / {app="b"} / {service_name="c"}`,
			want:  []string{"service_name", "app"},
		},
		{
			name:  "line filter s =~ vo vnútri stringu sa neparsuje",
			query: `{app="checkout"} |= "level=~\"error\""`,
			want:  []string{"app"},
		},
		{
			name:  "prázdny selector blok",
			query: `{}`,
			want:  nil,
		},
		{
			name:  "query bez selectora",
			query: `up`,
			want:  nil,
		},
		{
			name:  "prázdna query",
			query: ``,
			want:  nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := AbsenceQueryLabelKeys(tc.query)
			if !slices.Equal(got, tc.want) {
				t.Fatalf("AbsenceQueryLabelKeys(%q)=%v, čakám %v", tc.query, got, tc.want)
			}
			if again := AbsenceQueryLabelKeys(tc.query); !slices.Equal(got, again) {
				t.Fatalf("nedeterministické: %v vs %v", got, again)
			}
		})
	}
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
