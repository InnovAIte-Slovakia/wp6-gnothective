package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// assetPathProperty records the repository-relative location of a non-Go
// component so an auditor can trace it without leaving the SBOM.
const assetPathProperty = "gnot:asset:path"

// vendorAsset is one non-Go component that is vendored into the repository.
// Licenses are the upstream declarations required by and are never
// inferred from file contents.
type vendorAsset struct {
	Name    string
	Version string
	License string
	Path    string // repository-relative path that must exist
	Type    string // CycloneDX component type
	Digest  bool   // include a SHA-256 hash of the single file
}

// vendorAssets lists the vendored frontend/UI assets that are outside go.mod.
var vendorAssets = []vendorAsset{
	{
		Name:    "htmx.org",
		Version: "2.0.11",
		License: spdxZeroBSD,
		Path:    "web/assets/static/htmx.min.js",
		Type:    componentFile,
		Digest:  true,
	},
	{
		Name:    "htmx-ext-sse",
		Version: "2.2.4",
		License: spdxZeroBSD,
		Path:    "web/assets/static/htmx-ext-sse.min.js",
		Type:    componentFile,
		Digest:  true,
	},
	{
		Name:    "swagger-ui",
		Version: "",
		License: spdxApache2,
		Path:    "internal/api/docsui",
		Type:    componentLibrary,
	},
}

// fromInstruction matches FROM lines of a Dockerfile.
var fromInstruction = regexp.MustCompile(`(?mi)^\s*FROM\s+(\S+)`)

// splitImageRef splits "repo/name:tag@sha256:..." into repository, tag and
// digest. Missing parts are returned empty.
func splitImageRef(ref string) containerRef {
	repository, digest, _ := strings.Cut(ref, "@")
	tag := ""
	if idx := strings.LastIndex(repository, ":"); idx >= 0 && !strings.Contains(repository[idx:], "/") {
		tag = repository[idx+1:]
		repository = repository[:idx]
	}
	return containerRef{Repository: repository, Tag: tag, Digest: digest}
}

// containerBase extracts the runtime base image from the Dockerfile. The last
// FROM instruction is the runtime stage of the build.
func containerBase(root string) (containerRef, error) {
	data, err := os.ReadFile(filepath.Join(root, "Dockerfile"))
	if err != nil {
		return containerRef{}, fmt.Errorf("read Dockerfile: %w", err)
	}
	matches := fromInstruction.FindAllStringSubmatch(string(data), -1)
	if len(matches) == 0 {
		return containerRef{}, fmt.Errorf("dockerfile: no FROM instruction found")
	}
	return splitImageRef(matches[len(matches)-1][1]), nil
}

// fileDigest returns the hex SHA-256 of a file.
func fileDigest(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

// vendoredComponent turns one manifest entry into a CycloneDX component,
// failing when the declared asset is missing from the repository.
func vendoredComponent(root string, asset vendorAsset) (component, error) {
	abs := filepath.Join(root, filepath.FromSlash(asset.Path))
	if _, err := os.Stat(abs); err != nil {
		return component{}, fmt.Errorf("vendored asset %s: %w", asset.Path, err)
	}
	ref := "pkg:generic/" + asset.Name
	if asset.Version != "" {
		ref += "@" + asset.Version
	}
	item := component{
		Type:     asset.Type,
		BOMRef:   ref,
		Name:     asset.Name,
		Version:  asset.Version,
		Licenses: licenseChoices(asset.License),
		Properties: []property{
			{Name: assetPathProperty, Value: asset.Path},
		},
	}
	if !asset.Digest {
		return item, nil
	}
	digest, err := fileDigest(abs)
	if err != nil {
		return component{}, fmt.Errorf("digest %s: %w", asset.Path, err)
	}
	item.Hashes = []fileHash{{Alg: hashAlgSHA256, Content: digest}}
	return item, nil
}

// vendoredComponents renders every manifest entry, preserving manifest order.
func vendoredComponents(root string, assets []vendorAsset) ([]component, error) {
	items := make([]component, 0, len(assets))
	for _, asset := range assets {
		item, err := vendoredComponent(root, asset)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	return items, nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
