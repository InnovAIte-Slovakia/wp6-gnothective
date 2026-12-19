//go:build !race

package main

// m4DeadlineScale — neutrálna škála mimo -race: deadline-y ostanú presne
// také, aké boli pred škálovaním (5 s), takže non-race sémantika brány je
// identická. Twin súbor race_scaling_test.go drží faktor pre -race
// (pipeline 3542 / job 34440).
const m4DeadlineScale = 1 //nolint:unused // používa ho len m4exit-tagovaný súbor; untagged lint build ho nevidí.

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
