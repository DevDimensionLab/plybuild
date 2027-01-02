package clirelease

import (
	"strings"
	"testing"
)

func TestManifestDeclaresOnlyTheSingleRegistryFormat(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		formats []int
		valid   bool
	}{
		{[]int{12}, true},
		{[]int{11}, false},
		{[]int{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, false},
		{[]int{10, 11}, false},
		{[]int{}, false},
	} {
		m := Manifest{Kind: "PlyRelease@1", SchemaVersion: 1, Version: "2026.11.29-ccccccc", SourceCommit: strings.Repeat("c", 40), OS: "darwin", Arch: "arm64", SHA256: digest, SizeBytes: 1, RegistryFormats: tc.formats, InstallerSHA256: digest}
		if err := m.Validate(); (err == nil) != tc.valid {
			t.Fatalf("registry_formats %v: %v", tc.formats, err)
		}
	}
}

func TestManifestAcceptsOnlyTheDateAndCommitVersion(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for version, valid := range map[string]bool{
		"2026.11.29-077f5ee": true, "v1.2.3": false, "v0.0.0-dev.20261129.1": false,
		"2026.11.29-077f5ee-dirty": false, "2026.11.29-077F5EE": false, "26.11.29-077f5ee": false,
	} {
		m := Manifest{Kind: "PlyRelease@1", SchemaVersion: 1, Version: version, SourceCommit: strings.Repeat("c", 40), OS: "darwin", Arch: "arm64", SHA256: digest, SizeBytes: 1, RegistryFormats: []int{12}, InstallerSHA256: digest}
		if err := m.Validate(); (err == nil) != valid {
			t.Fatalf("version %q: %v", version, err)
		}
	}
}
