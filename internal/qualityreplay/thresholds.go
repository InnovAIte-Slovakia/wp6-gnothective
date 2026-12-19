package qualityreplay

import "math"

// Kalibrácia delta pásiem (review finding S-M3 — reziduálna položka 5).
//
// CI kontrakt (.gitlab-ci.yml:463-470) zakazuje ladenie prahov „od oka" a delta
// je REVIEW SIGNÁL, nie automatický fail. Pásmo preto nie je zvolené číslo, ale
// je odvodené z dát: polovičná šírka 2σ binomickej výberovej chyby podielu pri
// AKTUÁLNOM cykle,
//
//	p̂eff = (k+1)/(n+2)        — Agrestiho korekcia; pri p̂∈{0,1} by naivné σ=0
//	                            označilo každý posun za materiálny
//	band  = bandSigma * sqrt(p̂eff*(1-p̂eff)/n)
//
// Klasifikácia zmeny |Δ| voči pásmu: ok (v rámci očakávaného šumu), review
// (materiálna zmena — človek ju musí posúdiť, render ⚠), low-n (menej ako
// bandMinDenominator pozorovaní — pásmo nemá zmysel, render ~) alebo manual
// (absolútna hodnota, ktorá nie je podielom — pásmo neexistuje).
//
// VEDOMÉ OBMEDZENIE (v1): pásmo používa len n a p̂ AKTUÁLNEHO cyklu — je to
// jednostranná aproximácia dvojvýberovej otázky („zmenil sa podiel?"), nie test
// dvoch proporcií. Kalibrácia sa prehodnotí, keď budú ďalšie cykly; plné
// zdôvodnenie patrí do samostatného docs MR, nie do kódu.
const (
	// BandOK — |Δ| v rámci očakávanej výberovej chyby aktuálneho cyklu.
	BandOK = "ok"
	// BandReview — |Δ| mimo pásma; signál pre človeka (nikdy CI hard-fail).
	BandReview = "review"
	// BandLowN — n < bandMinDenominator; pásmo je štatisticky bezvýznamné.
	BandLowN = "low-n"
	// BandManual — hodnota nie je podiel (absolútny počet); pásmo neexistuje.
	BandManual = "manual"
)

const (
	// bandSigma — šírka pásma v smerodajných odchýlkach (2σ ≈ 95 % očakávania).
	bandSigma = 2.0
	// bandMinDenominator — pod týmto počtom pozorovaní pásmo nemá použiteľnú
	// šírku; zmena sa klasifikuje ako low-n, nikdy review.
	bandMinDenominator = 10
	// bandRateTolerance — hodnota sa považuje za podiel num/den, len ak sa od
	// neho nelíši viac než o zaokrúhlenie na 4 desatinné miesta (formát
	// metrics.json); inak je to absolútna metrika.
	bandRateTolerance = 1e-4
)

// NoiseBand — polovičná šírka 2σ pásma pre podielovú metriku. ok=false, ak
// pásmo neexistuje: null hodnota, prázdny menovateľ alebo absolútna hodnota
// (value nie je podielom numerator/denominator).
func NoiseBand(m Metric) (float64, bool) {
	if m.Value == nil || m.Denominator <= 0 {
		return 0, false
	}
	n := float64(m.Denominator)
	if math.Abs(*m.Value-float64(m.Numerator)/n) > bandRateTolerance {
		return 0, false
	}
	pEff := (float64(m.Numerator) + 1) / (n + 2)
	return bandSigma * math.Sqrt(pEff*(1-pEff)/n), true
}

// ClassifyDelta — klasifikácia zmeny metriky (BandOK/BandReview/BandLowN/
// BandManual). Prázdny reťazec = neklasifikované (null hodnota alebo chýbajúci
// referenčný cyklus) — render zostáva "—" ako doteraz.
func ClassifyDelta(m Metric, delta *float64) string {
	if delta == nil || m.Value == nil {
		return ""
	}
	band, ok := NoiseBand(m)
	if !ok {
		return BandManual
	}
	if m.Denominator < bandMinDenominator {
		return BandLowN
	}
	if math.Abs(*delta) > band {
		return BandReview
	}
	return BandOK
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
