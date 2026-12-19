//go:build race

package main

// m4DeadlineScale — škála wall-clock deadline-ov m4 exit brány pod -race.
//
// Pipeline 3542 / job 34440: pod race detektorom a contention
// runnera sa golden flow new→closed nedostal do cieľa za 5 s (posledný stav
// "stalled"), hoci ten istý SHA bez -race bol zelený. Instrumentácia
// spomaľuje vykonávaný kód aj DB bridging, takže 5 s okno potom meria
// režijný overhead, nie logiku. Faktor 6 = 5 s → 30 s; non-race beh drží
// scale 1 (race_scaling_norace_test.go) — sémantika brány je tam identická.
const m4DeadlineScale = 6

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
