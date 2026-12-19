package main

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"
)

// Fixed document identity values. specVersion 1.6 is asserted by the test and
// required by (CycloneDX 1.7, which syft emits, is not acceptable).
const (
	bomFormatValue   = "CycloneDX"
	specVersionValue = "1.6"
	schemaURL        = "http://cyclonedx.org/schema/bom-1.6.schema.json"
	bomVersion       = 1

	toolName    = "gnothective-sbomgen"
	toolVersion = "1.0.0"

	componentApplication = "application"
	componentContainer   = "container"
	componentFile        = "file"
	componentLibrary     = "library"

	scopeRequired = "required"
	hashAlgSHA256 = "SHA-256"

	// moduleClassProperty records whether a Go module is a direct requirement
	// of the main module or an indirect one.
	moduleClassProperty = "gnot:module:class"
	directLabel         = "direct"
	indirectLabel       = "indirect"

	// propertyTag records the image tag of a digest-pinned container.
	propertyTag = "gnot:container:tag"
)

// bom is a CycloneDX 1.6 JSON document. Field order is fixed by the struct
// layout and metadata.timestamp is deliberately absent so repeated runs are
// byte-identical (AK-3).
type bom struct {
	Schema       string      `json:"$schema"`
	BOMFormat    string      `json:"bomFormat"`
	SpecVersion  string      `json:"specVersion"`
	SerialNumber string      `json:"serialNumber"`
	Version      int         `json:"version"`
	Metadata     metadata    `json:"metadata"`
	Components   []component `json:"components"`
}

type metadata struct {
	Tools     tools     `json:"tools"`
	Component component `json:"component"`
}

type tools struct {
	Components []component `json:"components"`
}

type component struct {
	Type       string          `json:"type"`
	BOMRef     string          `json:"bom-ref"`
	Name       string          `json:"name"`
	Version    string          `json:"version,omitempty"`
	PURL       string          `json:"purl,omitempty"`
	Scope      string          `json:"scope,omitempty"`
	Hashes     []fileHash      `json:"hashes,omitempty"`
	Licenses   []licenseChoice `json:"licenses,omitempty"`
	Properties []property      `json:"properties,omitempty"`
}

type fileHash struct {
	Alg     string `json:"alg"`
	Content string `json:"content"`
}

type licenseChoice struct {
	License license `json:"license"`
}

type license struct {
	ID   string `json:"id,omitempty"`
	Name string `json:"name,omitempty"`
}

type property struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// containerRef is a parsed container image reference.
type containerRef struct {
	Repository string
	Tag        string
	Digest     string
}

// assemble is the complete, deterministic input set of both artefacts.
type assemble struct {
	root     string
	mainPath string
	goDeps   []moduleRecord
	vendored []vendorAsset
	base     containerRef
}

// goPurl builds the package URL of a Go module. Module paths are case
// sensitive, so they are emitted verbatim.
func goPurl(path, version string) string {
	if version == "" {
		return "pkg:golang/" + path
	}
	return "pkg:golang/" + path + "@" + version
}

// ociPurl builds the package URL of a digest-pinned container image.
func ociPurl(ref containerRef) string {
	name := ref.Repository
	if idx := strings.LastIndex(name, "/"); idx >= 0 {
		name = name[idx+1:]
	}
	purl := "pkg:oci/" + name
	if ref.Digest != "" {
		purl += "@" + ref.Digest
	}
	params := make([]string, 0, 2)
	if ref.Repository != "" {
		params = append(params, "repository_url="+ref.Repository)
	}
	if ref.Tag != "" {
		params = append(params, "tag="+ref.Tag)
	}
	if len(params) > 0 {
		purl += "?" + strings.Join(params, "&")
	}
	return purl
}

// licenseChoices wraps a detected license identifier. An unprovable license is
// reported by name as NOT DECLARED rather than invented as an SPDX id.
func licenseChoices(id string) []licenseChoice {
	if id == "" || id == notDeclared {
		return []licenseChoice{{License: license{Name: notDeclared}}}
	}
	return []licenseChoice{{License: license{ID: id}}}
}

// serialNumber derives a stable RFC 4122 version-5 shaped UUID from the
// document content. No random source and no clock are involved, so identical
// inputs always produce an identical serial number.
func serialNumber(parts []string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	var uuid [16]byte
	copy(uuid[:], sum[:16])
	uuid[6] = (uuid[6] & 0x0f) | 0x50
	uuid[8] = (uuid[8] & 0x3f) | 0x80
	return fmt.Sprintf("urn:uuid:%x-%x-%x-%x-%x",
		uuid[0:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:16])
}

// goComponent renders one Go module as a CycloneDX library component.
func goComponent(rec moduleRecord) component {
	purl := goPurl(rec.Path, rec.Version)
	class := directLabel
	if rec.Indirect {
		class = indirectLabel
	}
	return component{
		Type:     componentLibrary,
		BOMRef:   purl,
		Name:     rec.Path,
		Version:  rec.Version,
		PURL:     purl,
		Scope:    scopeRequired,
		Licenses: licenseChoices(rec.License),
		Properties: []property{
			{Name: moduleClassProperty, Value: class},
		},
	}
}

// containerComponent renders the runtime base image as a container component.
func containerComponent(ref containerRef) component {
	purl := ociPurl(ref)
	props := make([]property, 0, 1)
	if ref.Tag != "" {
		props = append(props, property{Name: propertyTag, Value: ref.Tag})
	}
	return component{
		Type:       componentContainer,
		BOMRef:     purl,
		Name:       ref.Repository,
		Version:    ref.Digest,
		PURL:       purl,
		Licenses:   licenseChoices(spdxApache2),
		Properties: props,
	}
}

// sortComponents orders components by type, name and version so output does not
// depend on map iteration or command output order.
func sortComponents(items []component) {
	for i := 1; i < len(items); i++ {
		for j := i; j > 0 && componentLess(items[j], items[j-1]); j-- {
			items[j], items[j-1] = items[j-1], items[j]
		}
	}
}

// componentLess compares two components by type, then name, then version.
func componentLess(a, b component) bool {
	if a.Type != b.Type {
		return a.Type < b.Type
	}
	if a.Name != b.Name {
		return a.Name < b.Name
	}
	return a.Version < b.Version
}

// buildDocument assembles the CycloneDX document from the resolved inputs.
func buildDocument(a assemble) (bom, error) {
	components := make([]component, 0, len(a.goDeps)+len(a.vendored)+1)
	for _, rec := range a.goDeps {
		components = append(components, goComponent(rec))
	}
	vendored, err := vendoredComponents(a.root, a.vendored)
	if err != nil {
		return bom{}, err
	}
	components = append(components, vendored...)
	components = append(components, containerComponent(a.base))
	sortComponents(components)

	parts := make([]string, 0, len(components)+3)
	parts = append(parts, specVersionValue, toolName+"@"+toolVersion, a.mainPath)
	for _, item := range components {
		parts = append(parts, item.BOMRef)
	}

	doc := bom{
		Schema:       schemaURL,
		BOMFormat:    bomFormatValue,
		SpecVersion:  specVersionValue,
		SerialNumber: serialNumber(parts),
		Version:      bomVersion,
		Metadata: metadata{
			Tools: tools{Components: []component{{
				Type:    componentApplication,
				BOMRef:  toolName + "@" + toolVersion,
				Name:    toolName,
				Version: toolVersion,
			}}},
			Component: component{
				Type:   componentApplication,
				BOMRef: goPurl(a.mainPath, ""),
				Name:   a.mainPath,
				PURL:   goPurl(a.mainPath, ""),
			},
		},
		Components: components,
	}
	return doc, nil
}

// marshalDocument serialises a document with a fixed two-space indent and a
// trailing newline.
func marshalDocument(doc bom) ([]byte, error) {
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("marshal sbom: %w", err)
	}
	return append(data, '\n'), nil
}

// Generated/modified by AI Kilo, used model gti-litellm/deepseek-v4.1-flash
