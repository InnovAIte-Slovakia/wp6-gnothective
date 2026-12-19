package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// SPDX identifiers this generator is able to prove from a license file. Any
// module whose license cannot be proven is reported as notDeclared — the
// generator never guesses (hard invariant).
const (
	notDeclared = "NOT DECLARED"

	spdxApache2   = "Apache-2.0"
	spdxBSD2      = "BSD-2-Clause"
	spdxBSD3      = "BSD-3-Clause"
	spdxISC       = "ISC"
	spdxMIT       = "MIT"
	spdxMPL2      = "MPL-2.0"
	spdxUnlicense = "Unlicense"
	spdxZeroBSD   = "0BSD"
	spdxGPL2      = "GPL-2.0-only"
	spdxGPL3      = "GPL-3.0-only"
	spdxAGPL3     = "AGPL-3.0-only"
	spdxLGPL21    = "LGPL-2.1-only"
	spdxLGPL3     = "LGPL-3.0-only"

	// needleGNUVersion3 is the version marker shared by the GNU version 3
	// license texts (GPL-3.0, LGPL-3.0, AGPL-3.0).
	needleGNUVersion3 = "version 3"
)

// licenseRule matches a license text when every needle is present. Needles are
// lower-case fragments so matching is case-insensitive.
type licenseRule struct {
	id      string
	needles []string
}

// licenseRules is ordered most-specific-first. A file matching several rules
// resolves to the first hit. Order matters in two documented cases:
//
//   - MPL-2.0 must precede the GNU family: the MPL text names the GNU licenses
//     in its "Secondary License" definition, so a GPL rule would otherwise
//     claim an MPL file (measured on pgregory.net/rapid v1.2.0).
//   - Apache-2.0 must precede BSD-3-Clause: some Apache projects bundle a BSD
//     appendix for the Go standard library code they vendor.
//
// Copyleft rules precede permissive ones because GNU texts embed each other
// (LGPL-3.0 quotes the GPL text).
var licenseRules = []licenseRule{
	{id: spdxMPL2, needles: []string{"mozilla public license version 2.0"}},
	{id: spdxAGPL3, needles: []string{"gnu affero general public license", needleGNUVersion3}},
	{id: spdxLGPL3, needles: []string{"gnu lesser general public license", needleGNUVersion3}},
	{id: spdxLGPL21, needles: []string{"gnu lesser general public license", "version 2.1"}},
	{id: spdxGPL3, needles: []string{"gnu general public license", needleGNUVersion3}},
	{id: spdxGPL2, needles: []string{"gnu general public license", "version 2"}},
	{id: spdxApache2, needles: []string{"apache license", "version 2.0"}},
	{id: spdxUnlicense, needles: []string{"free and unencumbered software released into the public domain"}},
	{id: spdxISC, needles: []string{"permission to use, copy, modify, and/or distribute this software", "provided that the above copyright notice"}},
	{id: spdxZeroBSD, needles: []string{"permission to use, copy, modify, and/or distribute this software"}},
	{id: spdxBSD3, needles: []string{"redistribution and use in source and binary forms", "neither the name"}},
	{id: spdxBSD2, needles: []string{"redistribution and use in source and binary forms"}},
	{id: spdxMIT, needles: []string{"permission is hereby granted, free of charge", "the above copyright notice and this permission notice"}},
}

// licenseFilePrefixes are the file name prefixes treated as license documents.
var licenseFilePrefixes = []string{"license", "licence", "copying"}

// matches reports whether every needle occurs in the lower-case license text.
func (r licenseRule) matches(lowerText string) bool {
	for _, needle := range r.needles {
		if !strings.Contains(lowerText, needle) {
			return false
		}
	}
	return true
}

// detectLicense classifies one license text and returns its SPDX identifier, or
// notDeclared when no rule proves a known identifier.
func detectLicense(text string) string {
	lower := strings.ToLower(text)
	for _, rule := range licenseRules {
		if rule.matches(lower) {
			return rule.id
		}
	}
	return notDeclared
}

// hasLicensePrefix reports whether a file name looks like a license document.
func hasLicensePrefix(name string) bool {
	for _, prefix := range licenseFilePrefixes {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// licenseFiles lists license documents directly inside dir. The result is
// sorted so traversal order — and therefore the detected license — is stable
// across runs and machines.
func licenseFiles(dir string) []string {
	if dir == "" {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var found []string
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		if hasLicensePrefix(strings.ToLower(entry.Name())) {
			found = append(found, filepath.Join(dir, entry.Name()))
		}
	}
	sort.Strings(found)
	return found
}

// moduleLicense resolves the license of one module directory. Unreadable or
// unrecognizable license documents yield notDeclared.
func moduleLicense(dir string) string {
	for _, path := range licenseFiles(dir) {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if id := detectLicense(string(data)); id != notDeclared {
			return id
		}
	}
	return notDeclared
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
